package api

import (
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// Every case uses two persisted fixture rows with the same registration IP.
// An ambiguous row must not bridge to the valid row via the history API or
// preview. Optional output feeds these exact handler responses to the frontend
// grouping implementation; it contains only synthetic fixture data.
func TestRelayUserRiskAmbiguousSnapshotActualBridge(t *testing.T) {
	const goodReasons = `[{"key":"registration_ip","score":25,"registration_ip":"203.0.113.20"}]`
	badReasons := `[{"key":"other","key":"registration_ip","score":25,"registration_ip":"203.0.113.20"}]`
	base := func(id int64) string {
		return fmt.Sprintf(`{"version":1,"status":"complete","registration":{"ip":"203.0.113.20","match_method":"registration_audit_email_exact","audit_log_ids":[%d]},"sources":[{"kind":"registration_audit","status":"confirmed","reference_ids":[%d]}]}`, id, id)
	}
	good := base(2)
	cases := []struct {
		name, snapshot, reasons, status string
		groups                          int
	}{
		{"source_duplicate", strings.Replace(good, `"status":"confirmed"`, `"status":"unexpected","status":"confirmed"`, 1), goodReasons, "unavailable", 2},
		{"source_alias", strings.Replace(good, `"status":"confirmed"`, `"status":"unexpected","STATUS":"confirmed"`, 1), goodReasons, "unavailable", 2},
		{"source_unicode_alias", strings.Replace(good, `"status":"confirmed"`, `"ſtatus":"confirmed"`, 1), goodReasons, "unavailable", 2},
		{"source_escaped_duplicate", strings.Replace(good, `"status":"confirmed"`, `"status":"unexpected","\u0073tatus":"confirmed"`, 1), goodReasons, "unavailable", 2},
		{"root_duplicate", strings.Replace(good, `"status":"complete"`, `"status":"none","status":"complete"`, 1), goodReasons, "unavailable", 2},
		{"registration_alias", strings.Replace(good, `"ip":"203.0.113.20"`, `"IP":"203.0.113.20"`, 1), goodReasons, "unavailable", 2},
		{"legacy_duplicate", `{}`, badReasons, "unavailable", 2},
		{"valid_snapshot", good, goodReasons, "complete", 1},
		{"valid_legacy", `null`, goodReasons, "legacy", 1},
		{"valid_escaped_key", strings.Replace(good, `"status":"confirmed"`, `"\u0073tatus":"confirmed"`, 1), goodReasons, "complete", 1},
	}
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := [][]driver.Value{
				{int64(2), int64(2), tc.reasons, tc.snapshot, at},
				{int64(1), int64(1), `[]`, base(1), at},
			}
			get := func(path string) json.RawMessage {
				steps := []degradationAPISQLStep{
					degradationAPIStationStep(),
					{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(2)}}},
					{contains: `FROM "relay_user_auto_disable_logs"`, columns: []string{"id", "user_id", "reasons_json", "association_evidence_json", "triggered_at"}, rows: rows},
				}
				w := httptest.NewRecorder()
				previewSecurityFixture(t, steps).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
				if w.Code != http.StatusOK {
					t.Fatalf("fixture handler status=%d", w.Code)
				}
				return json.RawMessage(append([]byte(nil), w.Body.Bytes()...))
			}
			history := get("/api/relay-stations/1/user-risk-auto-disable-logs")
			preview := get("/api/relay-stations/1/user-risk-auto-disable-associations/preview")
			var h struct {
				Data struct {
					Logs []struct {
						RegistrationIP string `json:"registration_ip"`
						Evidence       struct {
							Status string `json:"status"`
						} `json:"association_evidence"`
					} `json:"logs"`
					Consistent *bool `json:"history_consistency_verified"`
				} `json:"data"`
			}
			var p struct {
				Data struct {
					GroupsBefore struct {
						Count int `json:"count"`
					} `json:"groups_before"`
					GroupsAfter struct {
						Count int `json:"count"`
					} `json:"groups_after"`
					Writes     int  `json:"writes"`
					Consistent bool `json:"history_consistency_verified"`
					Incomplete bool `json:"history_incomplete"`
				} `json:"data"`
			}
			if json.Unmarshal(history, &h) != nil || json.Unmarshal(preview, &p) != nil || len(h.Data.Logs) != 2 {
				t.Fatal("fixture response decode failed")
			}
			if h.Data.Logs[0].Evidence.Status != tc.status || h.Data.Consistent == nil || *h.Data.Consistent {
				t.Fatal("incorrect history evidence or consistency projection")
			}
			if tc.status == "unavailable" && h.Data.Logs[0].RegistrationIP != "" {
				t.Fatal("unavailable evidence reused a registration IP")
			}
			if p.Data.GroupsBefore.Count != tc.groups || p.Data.GroupsAfter.Count != tc.groups || p.Data.Writes != 0 || !p.Data.Consistent || p.Data.Incomplete {
				t.Fatalf("incorrect preview grouping or completeness: %+v", p.Data)
			}
			if os.Getenv("USER_RISK_BRIDGE_EXPORT") == "1" {
				output, err := json.Marshal(map[string]json.RawMessage{"history": history, "preview": preview})
				if err != nil {
					t.Fatal("fixture output failed")
				}
				fmt.Printf("USER_RISK_BRIDGE %s %s\n", tc.name, base64.StdEncoding.EncodeToString(output))
			}
		})
	}
}
