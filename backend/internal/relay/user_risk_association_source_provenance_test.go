package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

// Exercises actual fixture audit list/detail -> scan -> minimal cache projection
// -> snapshot read. No network, user-list request, writes or real identities.
func TestUserRiskAssociationAuditProvenanceEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name, listAction, detailAction, listTime, detailTime string
		verified                                             bool
	}{
		{"complete", `,"action":"auth.register"`, `,"action":"auth.register"`, `,"created_at":"2026-10-18T03:00:00Z"`, `,"created_at":"2026-10-18T03:00:00Z"`, true},
		{"missing action", "", "", `,"created_at":"2026-10-18T03:00:00Z"`, `,"created_at":"2026-10-18T03:00:00Z"`, false},
		{"missing time", `,"action":"auth.register"`, `,"action":"auth.register"`, "", "", false},
		{"conflicting time", `,"action":"auth.register"`, `,"action":"auth.register"`, `,"created_at":"2026-10-18T03:00:00Z"`, `,"created_at":"2026-10-18T03:00:01Z"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
				calls = append(calls, r.URL.Path)
				switch r.URL.Path {
				case "/api/v1/admin/audit-logs":
					return 200, fmt.Sprintf(`{"code":0,"data":{"items":[{"id":11,"status_code":201,"client_ip":"203.0.113.20"%s%s}],"pages":1,"total":1}}`, tc.listAction, tc.listTime)
				case "/api/v1/admin/audit-logs/11":
					return 200, fmt.Sprintf(`{"code":0,"data":{"id":11,"status_code":201,"client_ip":"203.0.113.20","request_body":{"email":"fixture@example.com"}%s%s}}`, tc.detailAction, tc.detailTime)
				default:
					t.Fatalf("unexpected fixture path %s", r.URL.Path)
					return 500, ""
				}
			})
			users := []remoteUser{{ID: 7, Email: "fixture@example.com"}}
			const key = "offline-fixture-key"
			scan := service.registrationIPsScan(context.Background(), "https://association-fixture.invalid", key, users)
			if !reflect.DeepEqual(calls, []string{"/api/v1/admin/audit-logs", "/api/v1/admin/audit-logs/11"}) || len(scan.Audits) != 1 {
				t.Fatalf("unexpected audit scan: %v (%d rows)", calls, len(scan.Audits))
			}
			info := scan.Info[7]
			rows := registrationAuditEvidenceRows(1, key, users, scan)
			if len(rows) != 1 || rows[0].SourceVerified != tc.verified || info.SourceVerified != tc.verified {
				t.Fatalf("source marker incorrect: rows=%+v info=%+v", rows, info)
			}
			if tc.name == "missing action" && rows[0].Action != "" || tc.name == "missing time" && !rows[0].AuditCreatedAt.IsZero() {
				t.Fatalf("unknown fields were synthesized: %+v", rows[0])
			}
			// The source marker affects provenance, not observation points or ownership.
			config := DefaultUserRiskConfig()
			signals := userRiskSignals{Complete: true}
			actual := evaluateUserRisk(users[0], info, UserUsageStats{}, signals, config)
			flipped := info
			flipped.SourceVerified = !info.SourceVerified
			comparison := evaluateUserRisk(users[0], flipped, UserUsageStats{}, signals, config)
			if actual.Score != comparison.Score || actual.Level != comparison.Level || !reflect.DeepEqual(actual.Reasons, comparison.Reasons) {
				t.Fatal("provenance changed risk score or explanation")
			}
			encoded, err := json.Marshal(actual.Associations)
			if err != nil {
				t.Fatal(err)
			}
			log := storage.RelayUserAutoDisableLog{ID: 4, UserID: 7, Email: users[0].Email, TriggeredAt: time.Now().UTC(), AssociationEvidenceJSON: string(encoded)}
			snapshot := UserAssociationEvidenceFromLog(log)
			if snapshot.Registration != nil || len(snapshot.ConcurrentUserIDs) != 0 || snapshot.Status != "partial" {
				t.Fatalf("audit provenance became historical identity proof: %+v", snapshot)
			}
			// Even verified historical cache cannot establish current identity.
			if matches, complete := service.HistoricalRegistrationMatches(nil, []storage.RelayUserAutoDisableLog{log}, rows); complete || len(matches) != 0 {
				t.Fatal("historical cache was accepted without current-user projection")
			}
			if strings.Contains(string(encoded), users[0].Email) {
				t.Fatal("email leaked into association projection")
			}
		})
	}
}

func TestUserRiskAssociationOldCacheDoesNotConfirmNewSnapshot(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	users := []remoteUser{{ID: 7, Email: "fixture@example.com"}}
	const key = "offline-fixture-key"
	row := storage.RelayRegistrationAuditEvidence{RelayStationID: 1, AuditLogID: 11, Action: "auth.register", AuditCreatedAt: at, StatusCode: 201, ClientIP: "203.0.113.20", MatchedUserID: 7, MatchStatus: "confirmed", EmailFingerprint: registrationAuditEmailFingerprint(1, key, users[0].Email), ScanComplete: true, SourceVerified: false, DetailFetchedAt: &at}
	watermark := storage.RelayRegistrationAuditEvidence{RelayStationID: 1, AuditLogID: 0, ScanComplete: true, LastSeenAt: at}
	info, ok := registrationIPsFromCache(1, key, users, []storage.RelayRegistrationAuditEvidence{row, watermark}, time.Now().UTC())
	if !ok || !info[7].ExactMatch || info[7].SourceVerified {
		t.Fatalf("legacy cache provenance was elevated: %+v, %v", info[7], ok)
	}
	evidence := associationEvidenceForRisk(users[0], info[7], userRiskSignals{Complete: true}, DefaultUserRiskConfig())
	if evidence.Registration != nil || evidence.Status != "partial" {
		t.Fatalf("old cache created trusted snapshot: %+v", evidence)
	}

	// Missing raw action/time keep the historical cache scoring fallback in
	// memory only; even an inconsistent true marker cannot verify the source.
	unknown := row
	unknown.Action = ""
	unknown.AuditCreatedAt = time.Time{}
	unknown.LastSeenAt = at
	unknown.SourceVerified = true
	unknownInfo, ok := registrationIPsFromCache(1, key, users, []storage.RelayRegistrationAuditEvidence{unknown, watermark}, time.Now().UTC())
	if !ok || unknownInfo[7].SourceVerified || unknownInfo[7].Count != info[7].Count || unknownInfo[7].BurstCount != info[7].BurstCount {
		t.Fatalf("unknown source changed cache score inputs or became verified: %+v", unknownInfo[7])
	}
	unknownEvidence := associationEvidenceForRisk(users[0], unknownInfo[7], userRiskSignals{Complete: true}, DefaultUserRiskConfig())
	if unknownEvidence.Registration != nil || unknownEvidence.Status != "partial" || !unknown.AuditCreatedAt.IsZero() || unknown.Action != "" {
		t.Fatalf("unknown source lost provenance or created a trusted snapshot: %+v", unknownEvidence)
	}
}
