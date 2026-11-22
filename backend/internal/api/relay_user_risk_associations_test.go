package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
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

const associationFixtureAPIKey = "offline-only-station-key"

func associationFixtureFingerprint(email string) string {
	mac := hmac.New(sha256.New, []byte(fmt.Sprintf("gateway-ops/registration-email/%d\x00%s", 1, associationFixtureAPIKey)))
	_, _ = mac.Write([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(mac.Sum(nil))
}

func associationFixtureStation(t *testing.T) (*storage.RelayStation, *crypto.Cipher) {
	t.Helper()
	cipher, err := crypto.NewCipher("offline-association-test-cipher")
	if err != nil {
		t.Fatal(err)
	}
	value, err := cipher.Encrypt(associationFixtureAPIKey)
	if err != nil {
		t.Fatal(err)
	}
	return &storage.RelayStation{ID: 1, BaseURL: "https://fixture.invalid", APIKeyCipher: value}, cipher
}

func associationFixtureStationStep(station *storage.RelayStation) degradationAPISQLStep {
	if station == nil {
		return degradationAPIStationStep()
	}
	return degradationAPISQLStep{contains: `FROM "relay_stations"`, columns: []string{"id", "base_url", "api_key_cipher"}, rows: [][]driver.Value{{int64(station.ID), station.BaseURL, station.APIKeyCipher}}}
}

// The scripted SQL rejects all mutations and unexpected queries. A nil cipher
// exercises unavailable enrichment; other cases use only a local HTTP fixture.
func userRiskAssociationLogsAPI(t *testing.T, rows [][]driver.Value, station *storage.RelayStation, cipher *crypto.Cipher) *gin.Engine {
	return userRiskAssociationLogsAPIWithCache(t, rows, nil, station, cipher)
}

func userRiskAssociationLogsAPIWithCache(t *testing.T, rows, cacheRows [][]driver.Value, station *storage.RelayStation, cipher *crypto.Cipher) *gin.Engine {
	t.Helper()
	steps := []degradationAPISQLStep{
		associationFixtureStationStep(station),
		{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(len(rows))}}},
		{contains: `FROM "relay_user_auto_disable_logs"`, columns: []string{"id", "user_id", "email", "risk_score", "threshold", "reasons_json", "triggered_at"}, rows: rows, check: func(query string, args []driver.NamedValue) {
			if len(args) != 2 || args[0].Value != int64(1) || (args[1].Value != int64(101) && args[1].Value != int64(2001)) {
				t.Fatalf("wrong history station/limit: SQL=%s args=%+v", query, args)
			}
		}},
	}
	// No current-user projection is available: any cache query is unexpected.
	_ = cacheRows
	state := &degradationAPISQL{t: t, steps: steps}
	sqlDB := sql.OpenDB(degradationAPIConnector{state: state})
	t.Cleanup(func() {
		_ = sqlDB.Close()
		if len(state.steps) != 0 {
			t.Errorf("%d unconsumed association API SQL steps", len(state.steps))
		}
	})
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	repo := storage.NewRelayStations(db)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerRelayStations(r.Group("/api"), &Deps{Relay: relay.NewService(repo, cipher), RelayStations: repo})
	return r
}

func TestRelayUserRiskAutoDisableLogsHistoryIsLocalOnly(t *testing.T) {
	calls := make(chan string, 10)
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	rows := [][]driver.Value{
		{int64(1), int64(7), "person@example.com", int64(60), int64(50), `[{"key":"registration_ip","score":25,"registration_ip":"203.0.113.99"}]`, at},
		{int64(2), int64(7), "person@example.com", int64(60), int64(50), `[{"key":"registration_ip","score":25,"observed":2}]`, at},
		{int64(3), int64(8), "related@example.com", int64(60), int64(50), `[{"key":"same_ip_concurrent","score":35,"observed":2}]`, at},
	}
	// History reads are local-only: opening the page must not enumerate upstream users or audits.
	r := userRiskAssociationLogsAPI(t, rows, nil, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/user-risk-auto-disable-logs", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("legacy enrichment response: %d %s", w.Code, w.Body.String())
	}
	var out struct {
		Data struct {
			Logs     []relayUserAutoDisableLogView `json:"logs"`
			Complete bool                          `json:"association_data_complete"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Data.Complete || len(out.Data.Logs) != 3 || len(calls) != 0 {
		t.Fatalf("local-only history/calls incorrect: %s, calls=%d", w.Body.String(), len(calls))
	}
	for i, want := range []string{"203.0.113.99", "", ""} {
		log := out.Data.Logs[i]
		if log.RegistrationIP != want || len(log.Reasons[0].RelatedUserIDs) != 0 {
			t.Fatalf("log %d local snapshot changed: %+v", i, log)
		}
		if i > 0 && (log.Reasons[0].RegistrationIP != "" || log.RegistrationIP != "") {
			t.Fatalf("read-time IP was written into historical reason: %+v", log)
		}
	}
}

func associationPreviewFixtureRows(at time.Time) ([][]driver.Value, [][]driver.Value) {
	logs := [][]driver.Value{
		{int64(10), int64(7), "person@example.com", int64(60), int64(50), `[]`, at},
		{int64(11), int64(8), "related@example.com", int64(60), int64(50), `[]`, at.Add(time.Second)},
	}
	cache := [][]driver.Value{
		{int64(1), int64(1), int64(100), "auth.register", at, int64(201), "203.0.113.50", int64(7), "confirmed", associationFixtureFingerprint("person@example.com"), true, at, at, nil, "", at, at},
		{int64(2), int64(1), int64(101), "auth.register", at, int64(201), "203.0.113.50", int64(8), "confirmed", associationFixtureFingerprint("related@example.com"), true, at, at, nil, "", at, at},
	}
	return logs, cache
}

func TestRelayUserRiskAutoDisableLogsDoNotEnrichFromUnverifiedLocalCache(t *testing.T) {
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	logs, cache := associationPreviewFixtureRows(at)
	station, cipher := associationFixtureStation(t)
	r := userRiskAssociationLogsAPIWithCache(t, logs, cache, station, cipher)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/user-risk-auto-disable-logs", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("history response: %d %s", w.Code, w.Body.String())
	}
	var out struct {
		Data struct {
			Logs     []relayUserAutoDisableLogView `json:"logs"`
			Complete bool                          `json:"association_data_complete"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Data.Complete || len(out.Data.Logs) != 2 {
		t.Fatalf("unverified cache must remain incomplete: %s", w.Body.String())
	}
	for index, log := range out.Data.Logs {
		if log.RegistrationIP != "" || log.AssociationEvidence.Registration != nil {
			t.Fatalf("log %d was enriched without verified current identity: %+v", index, log)
		}
		if len(log.Reasons) != 0 {
			t.Fatalf("history snapshot changed: %+v", log.Reasons)
		}
	}
}

func TestRelayUserRiskAutoDisableAssociationsPreviewRejectsUnverifiedCacheWithoutLeaks(t *testing.T) {
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	logs, cache := associationPreviewFixtureRows(at)
	station, cipher := associationFixtureStation(t)
	r := userRiskAssociationLogsAPIWithCache(t, logs, cache, station, cipher)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/user-risk-auto-disable-associations/preview", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("preview status: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, secret := range []string{"person@example.com", "related@example.com", "203.0.113.50", "registration_ip", "ReasonsJSON"} {
		if strings.Contains(body, secret) {
			t.Fatalf("preview leaked %q: %s", secret, body)
		}
	}
	var out struct {
		Data struct {
			Writes               int `json:"writes"`
			ExpectedGroupChanges int `json:"expected_group_changes"`
			GroupsBefore         struct {
				Count int `json:"count"`
			} `json:"groups_before"`
			GroupsAfter struct {
				Count int `json:"count"`
			} `json:"groups_after"`
			Records []struct {
				Outcome    string  `json:"outcome"`
				SourceKind string  `json:"source_kind"`
				References []int64 `json:"source_reference_ids"`
				WouldWrite bool    `json:"would_write"`
			} `json:"records"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Data.Writes != 0 || out.Data.ExpectedGroupChanges != 0 || out.Data.GroupsBefore.Count != 2 || out.Data.GroupsAfter.Count != 2 || len(out.Data.Records) != 2 {
		t.Fatalf("unverified cache changed preview groups: %s", body)
	}
	for _, record := range out.Data.Records {
		if record.Outcome != "not_checked" || record.SourceKind != "none" || record.WouldWrite || len(record.References) != 0 {
			t.Fatalf("unexpected redacted preview record: %+v", record)
		}
	}
}

func TestRelayUserRiskAutoDisableAssociationsPreviewIsRedactedAndReadOnly(t *testing.T) {
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	rows := [][]driver.Value{{int64(1), int64(7), "person@example.com", int64(60), int64(50), `[{"key":"registration_ip","score":25,"registration_ip":"203.0.113.10"}]`, at}}
	r := userRiskAssociationLogsAPI(t, rows, nil, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/user-risk-auto-disable-associations/preview", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("preview status: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, secret := range []string{"person@example.com", "203.0.113.10", "registration_ip", "score"} {
		if strings.Contains(body, secret) {
			t.Fatalf("preview leaked %q: %s", secret, body)
		}
	}
	var out struct {
		Data struct {
			Mode    string `json:"mode"`
			Writes  int    `json:"writes"`
			Records []struct {
				LogID      uint `json:"log_id"`
				WouldWrite bool `json:"would_write"`
			} `json:"records"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Data.Mode != "dry-run" || out.Data.Writes != 0 || len(out.Data.Records) != 1 || out.Data.Records[0].LogID != 1 || out.Data.Records[0].WouldWrite {
		t.Fatalf("preview is not a redacted no-write result: %s", body)
	}
}

func TestRelayUserRiskAutoDisableLogsAssociationFieldsAndBestEffortFailure(t *testing.T) {
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	snapshot := func(id int64, ip string) []driver.Value {
		return []driver.Value{id, int64(7), "person@example.com", int64(60), int64(50), `[{"key":"registration_ip","score":25,"registration_ip":"` + ip + `"},{"key":"same_ip_concurrent","score":35,"related_user_ids":[8,9]}]`, at}
	}
	legacy := []driver.Value{int64(3), int64(8), "legacy@example.com", int64(60), int64(50), `[{"key":"registration_ip","score":25,"observed":2},{"key":"same_ip_concurrent","score":35,"observed":2}]`, at}
	for _, tc := range []struct {
		name     string
		rows     [][]driver.Value
		ips      []string
		complete bool
	}{
		{"empty", nil, []string{}, true},
		{"per-log snapshots", [][]driver.Value{snapshot(1, "203.0.113.10"), snapshot(2, "203.0.113.11")}, []string{"203.0.113.10", "203.0.113.11"}, true},
		{"legacy enrichment unavailable", [][]driver.Value{legacy}, []string{""}, false},
		{"mixed history still loads", [][]driver.Value{snapshot(1, "203.0.113.10"), legacy}, []string{"203.0.113.10", ""}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := userRiskAssociationLogsAPI(t, tc.rows, nil, nil)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/user-risk-auto-disable-logs", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("existing history blocked by enrichment: %d %s", w.Code, w.Body.String())
			}
			var out struct {
				Data struct {
					Logs     []relayUserAutoDisableLogView `json:"logs"`
					Complete *bool                         `json:"association_data_complete"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if out.Data.Complete == nil || *out.Data.Complete != tc.complete {
				t.Fatalf("association completeness missing/wrong: %s", w.Body.String())
			}
			ips := make([]string, 0, len(out.Data.Logs))
			for _, log := range out.Data.Logs {
				ips = append(ips, log.RegistrationIP)
				if log.UserID == 7 && (!reflect.DeepEqual(log.Reasons[1].RelatedUserIDs, []int64{8, 9}) || log.Reasons[0].RegistrationIP != log.RegistrationIP) {
					t.Fatalf("explicit reason evidence was altered: %+v", log)
				}
				if log.UserID == 8 && (log.RegistrationIP != "" || log.Reasons[0].RegistrationIP != "" || len(log.Reasons[1].RelatedUserIDs) != 0) {
					t.Fatalf("legacy counts became fake association evidence: %+v", log)
				}
			}
			if !reflect.DeepEqual(ips, tc.ips) {
				t.Fatalf("top-level per-log IPs=%v, want %v", ips, tc.ips)
			}
			var raw struct {
				Data struct {
					Logs []map[string]any `json:"logs"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
				t.Fatal(err)
			}
			for i, ip := range tc.ips {
				if _, ok := raw.Data.Logs[i]["registration_ip"]; ok != (ip != "") {
					t.Fatalf("optional IP field serialization wrong: %s", w.Body.String())
				}
			}
		})
	}
}
