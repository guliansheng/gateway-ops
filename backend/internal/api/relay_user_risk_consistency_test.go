package api

import (
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRelayUserRiskPreviewSnapshotScopeAndLimits(t *testing.T) {
	at := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name               string
		total, rows, limit int
		initialCursor      bool
		wantScanned        int
		wantCountMatches   bool
		wantMore           bool
	}{
		{"empty history", 0, 0, 2, false, 0, true, false},
		{"small history", 1, 1, 2, false, 1, true, false},
		{"unexpected short result", 4, 3, 2, false, 3, false, false},
		{"cursor excludes earlier history", 4, 2, 2, true, 2, false, false},
		{"page budget", 41, 41, 2, false, 40, false, true},
		{"record cap 2000", 2000, 2000, 100, false, 2000, true, false},
		{"record cap 2001", 2001, 2001, 200, false, 2000, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := make([][]driver.Value, tc.rows)
			for i := range rows {
				id := int64(tc.rows - i)
				rows[i] = []driver.Value{id, id, `[]`, at}
			}
			steps := []degradationAPISQLStep{
				degradationAPIStationStep(),
				{contains: `SELECT count(*) FROM "relay_user_auto_disable_logs"`, columns: []string{"count"}, rows: [][]driver.Value{{int64(tc.total)}}},
				{contains: `FROM "relay_user_auto_disable_logs"`, columns: []string{"id", "user_id", "reasons_json", "triggered_at"}, rows: rows, check: func(_ string, args []driver.NamedValue) {
					if args[len(args)-1].Value != int64(min(tc.limit*20, 2000)+1) {
						t.Fatalf("incorrect bounded lookahead limit: %v", args)
					}
				}},
			}
			r := previewSecurityFixture(t, steps)
			url := fmt.Sprintf("/api/relay-stations/1/user-risk-auto-disable-associations/preview?limit=%d", tc.limit)
			if tc.initialCursor {
				url += "&cursor=" + base64.RawURLEncoding.EncodeToString([]byte(at.Format(time.RFC3339Nano)+"|3"))
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
			var out struct {
				Data struct {
					Scanned                  int    `json:"scanned_logs"`
					Writes                   int    `json:"writes"`
					CountMatches             bool   `json:"history_count_matches_total"`
					ConsistencyVerified      bool   `json:"history_consistency_verified"`
					ConsistencyScope         string `json:"history_consistency_scope"`
					Incomplete               bool   `json:"history_incomplete"`
					AssociationComplete      bool   `json:"association_data_complete"`
					RegistrationVerification bool   `json:"registration_verification_available"`
					HasMore                  bool   `json:"has_more"`
					NextCursor               string `json:"next_cursor"`
				} `json:"data"`
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
				t.Fatalf("preview failed: status %d", w.Code)
			}
			d := out.Data
			if d.Scanned != tc.wantScanned || d.Writes != 0 || d.CountMatches != tc.wantCountMatches ||
				!d.ConsistencyVerified || d.ConsistencyScope != "request" || d.Incomplete == tc.wantCountMatches ||
				d.AssociationComplete != (tc.total == 0) || d.RegistrationVerification || d.HasMore != tc.wantMore {
				t.Fatalf("incorrect preview scope or completeness: %+v", d)
			}
			if tc.wantMore {
				last := tc.rows - tc.wantScanned + 1
				cursor := base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "%s|%d", at.Format(time.RFC3339Nano), last))
				if d.NextCursor != cursor {
					t.Fatalf("continuation did not use the final returned row: %q", d.NextCursor)
				}
			} else if d.NextCursor != "" {
				t.Fatalf("unexpected continuation: %q", d.NextCursor)
			}
		})
	}
}
