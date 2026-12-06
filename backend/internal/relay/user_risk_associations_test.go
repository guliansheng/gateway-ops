package relay

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func TestUserRiskAssociationSignalsKeepDirectPairsAndExistingPeaks(t *testing.T) {
	start := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	event := func(id int64, ip string, from, until int) riskUsageEvent {
		return riskUsageEvent{UserID: id, IPAddress: ip, StartedAt: start.Add(time.Duration(from) * time.Second), EndedAt: start.Add(time.Duration(until) * time.Second)}
	}
	events := []riskUsageEvent{
		event(3, "203.0.113.10", 4, 7),
		event(1, "203.0.113.10", 0, 3),
		event(2, "203.0.113.10", 2, 5),
		event(2, "203.0.113.10", 2, 5),   // Repeated calls are not extra users.
		event(4, "203.0.113.11", 0, 3),   // Same counts/time, different IP.
		event(5, "203.0.113.10", 30, 31), // Same IP outside the window.
	}
	signals := userRiskSignalsFromUsage(events, 0)
	want := map[int64][]int64{1: {2}, 2: {1, 3}, 3: {2}}
	if !reflect.DeepEqual(signals.SameIPRelatedUserIDs, want) {
		t.Fatalf("direct same-IP relations = %#v, want %#v", signals.SameIPRelatedUserIDs, want)
	}
	for _, id := range []int64{1, 2, 3} {
		if signals.SameIPConcurrentUsers[id] != 2 {
			t.Fatalf("user %d peak = %d, want unchanged peak 2 (not overlap-chain size)", id, signals.SameIPConcurrentUsers[id])
		}
	}
	if signals.SameIPConcurrentUsers[4] != 1 || signals.SameIPConcurrentUsers[5] != 1 {
		t.Fatalf("isolated maxima changed: %#v", signals.SameIPConcurrentUsers)
	}
}

func TestUserRiskAssociationSignalsUseConfiguredWindowAndRejectInvalidEvidence(t *testing.T) {
	start := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		ip          string
		left, right int64
		want        bool
	}{
		{"valid", "203.0.113.10", 7, 9, true},
		{"ipv6", "2001:db8::1", 7, 9, true},
		{"empty IP", "", 7, 9, false},
		{"malformed IP", "unknown", 7, 9, false},
		{"loopback IP", "127.0.0.1", 7, 9, false},
		{"zero user", "203.0.113.10", 0, 9, false},
		{"negative user", "203.0.113.10", 7, -9, false},
		{"same user", "203.0.113.10", 7, 7, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []riskUsageEvent{
				{UserID: tc.left, IPAddress: tc.ip, StartedAt: start, EndedAt: start.Add(time.Second)},
				{UserID: tc.right, IPAddress: tc.ip, StartedAt: start.Add(5 * time.Second), EndedAt: start.Add(6 * time.Second)},
			}
			signals := userRiskSignalsFromUsage(events, 5*time.Second)
			if tc.want {
				if !reflect.DeepEqual(signals.SameIPRelatedUserIDs[tc.left], []int64{tc.right}) || !reflect.DeepEqual(signals.SameIPRelatedUserIDs[tc.right], []int64{tc.left}) {
					t.Fatalf("configured-window pair not recorded: %#v", signals.SameIPRelatedUserIDs)
				}
			} else if len(signals.SameIPRelatedUserIDs) != 0 {
				t.Fatalf("invalid evidence created a relation: %#v", signals.SameIPRelatedUserIDs)
			}
			if len(userRiskSignalsFromUsage(events, 4*time.Second).SameIPRelatedUserIDs) != 0 {
				t.Fatal("non-overlapping events outside configured window created a relation")
			}
		})
	}
}

func TestUserRiskAssociationExplanationSnapshotsOnlyScoredMatchingReasons(t *testing.T) {
	user := remoteUser{ID: 7, Email: "person@example.com", CreatedAt: time.Now().Add(-48 * time.Hour)}
	config := DefaultUserRiskConfig()
	info := registrationIPInfo{IP: "203.0.113.10", Count: 5, ExactMatch: true}
	signals := userRiskSignals{
		SameIPConcurrentUsers: map[int64]int{7: 4}, SameIPRelatedUserIDs: map[int64][]int64{7: {9, 8, 9, 7, 0, -2}},
		SameUserConcurrentIPs: map[int64]int{7: 2},
	}
	evaluation := evaluateUserRisk(user, info, UserUsageStats{}, signals, config)
	if evaluation.Score != 100 || len(evaluation.Details) != 3 {
		t.Fatalf("risk scoring changed: %+v", evaluation)
	}
	for _, detail := range evaluation.Details {
		switch detail.Key {
		case "registration_ip":
			if detail.Score != 31 || detail.RegistrationIP != info.IP || len(detail.RelatedUserIDs) != 0 {
				t.Fatalf("registration snapshot = %+v", detail)
			}
		case "same_ip_concurrent":
			if detail.Score != 45 || !reflect.DeepEqual(detail.RelatedUserIDs, []int64{8, 9}) || detail.RegistrationIP != "" {
				t.Fatalf("concurrent snapshot = %+v", detail)
			}
		default:
			if detail.RegistrationIP != "" || len(detail.RelatedUserIDs) != 0 {
				t.Fatalf("unrelated reason gained association evidence: %+v", detail)
			}
		}
	}
	withoutEvidence := signals
	withoutEvidence.SameIPRelatedUserIDs = nil
	info.ExactMatch = false
	baseline := evaluateUserRisk(user, info, UserUsageStats{}, withoutEvidence, config)
	if baseline.Score != evaluation.Score || baseline.Level != evaluation.Level || !reflect.DeepEqual(baseline.Reasons, evaluation.Reasons) {
		t.Fatal("association evidence changed scores, levels, or explanations")
	}
	if UserRiskRegistrationIP(baseline.Details) != "" {
		t.Fatal("creation-time fallback was snapshotted as precise registration evidence")
	}
	config.RegistrationIPWeight, config.SameIPConcurrentWeight = 0, 0
	if got := evaluateUserRisk(user, info, UserUsageStats{}, signals, config); len(got.Details) != 1 || got.Details[0].Key != "same_user_multi_ip" {
		t.Fatalf("zero-scored association reasons were emitted: %+v", got)
	}
	config = DefaultUserRiskConfig()
	config.RegistrationIPMinAccounts, config.SameIPConcurrentMinUsers = 6, 6
	if got := evaluateUserRisk(user, info, UserUsageStats{}, signals, config); len(got.Details) != 1 || got.Details[0].Key != "same_user_multi_ip" {
		t.Fatalf("below-threshold association reasons were emitted: %+v", got)
	}
}

func TestUserAssociationEvidenceRejectsInvalidRegistrationIP(t *testing.T) {
	evidence, versioned := ParseUserAssociationEvidence(`{"version":1,"status":"complete","registration":{"ip":"not-an-ip","match_method":"registration_audit_email_exact"},"sources":[{"kind":"registration_audit","status":"confirmed"}]}`, nil)
	if !versioned || evidence.Registration != nil || evidence.Status != "unavailable" {
		t.Fatalf("invalid registration evidence accepted: %#v versioned=%v", evidence, versioned)
	}
}

func TestUserAssociationEvidenceIncompleteSourcesNeverBecomeComplete(t *testing.T) {
	for _, status := range []string{"partial", "unavailable", "ambiguous", "missing_email", "source_conflict", "invalid_ip", "detail_unavailable", "incomplete_scan"} {
		t.Run(status, func(t *testing.T) {
			raw := fmt.Sprintf(`{"version":1,"status":"complete","registration":{"ip":"203.0.113.20","match_method":"registration_audit_email_exact","audit_log_ids":[7]},"sources":[{"kind":"registration_audit","status":"confirmed","reference_ids":[7]},{"kind":"registration_audit","status":%q}]}`, status)
			evidence, versioned := ParseUserAssociationEvidence(raw, nil)
			if !versioned || evidence.Status != "partial" || evidence.Registration == nil || len(evidence.Sources) != 2 {
				t.Fatalf("incomplete source was masked or lost: %+v versioned=%v", evidence, versioned)
			}
			raw = fmt.Sprintf(`{"version":1,"status":"none","sources":[{"kind":"registration_audit","status":%q}]}`, status)
			evidence, versioned = ParseUserAssociationEvidence(raw, nil)
			if !versioned || evidence.Status != "partial" || evidence.hasConfirmedEvidence() {
				t.Fatalf("incomplete source was treated as complete absence: %+v versioned=%v", evidence, versioned)
			}
		})
	}
}

func TestUserRiskAssociationReasonJSONIsBackwardCompatible(t *testing.T) {
	old := `[{"key":"registration_ip","label":"同注册 IP","condition":"count >= 2","observed":5,"threshold":2,"base_score":25,"increment_score":2,"score":31,"calculation":"25 + 3 * 2 = 31"}]`
	var reasons []UserRiskReason
	if err := json.Unmarshal([]byte(old), &reasons); err != nil {
		t.Fatal(err)
	}
	if UserRiskRegistrationIP(reasons) != "" || len(reasons[0].RelatedUserIDs) != 0 {
		t.Fatal("legacy counts were converted into association evidence")
	}
	body, err := json.Marshal(reasons)
	if err != nil {
		t.Fatal(err)
	}
	var oldFields, roundtripFields []map[string]any
	if err := json.Unmarshal([]byte(old), &oldFields); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &roundtripFields); err != nil || !reflect.DeepEqual(oldFields, roundtripFields) {
		t.Fatalf("old reason JSON fields changed: %s, error %v", body, err)
	}
	reasons[0].RegistrationIP = "203.0.113.10"
	reasons = append(reasons, UserRiskReason{Key: "same_ip_concurrent", Score: 35, RelatedUserIDs: []int64{8, 9}})
	body, err = json.Marshal(reasons)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []UserRiskReason
	if err := json.Unmarshal(body, &decoded); err != nil || !reflect.DeepEqual(reasons, decoded) || UserRiskRegistrationIP(decoded) != "203.0.113.10" {
		t.Fatalf("snapshot did not roundtrip: %s, error %v", body, err)
	}
	for _, reason := range []UserRiskReason{
		{Key: "suspicious_email", Score: 10, RegistrationIP: "203.0.113.10"},
		{Key: "registration_ip", Score: 0, RegistrationIP: "203.0.113.10"},
		{Key: "registration_ip", Score: 25, RegistrationIP: "not-an-ip"},
	} {
		if UserRiskRegistrationIP([]UserRiskReason{reason}) != "" {
			t.Fatalf("non-evidence accepted as registration snapshot: %+v", reason)
		}
	}
}

func userRiskAssociationService(t *testing.T, handler func(*http.Request) (int, string)) *Service {
	t.Helper()
	station := degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id", "base_url", "api_key_cipher"}, rows: [][]driver.Value{{int64(3), "https://association-fixture.invalid", ""}}}
	service, ciphertext := userRiskWhitelistFixture(t, []degradationRunSQLStep{station}, func(r *http.Request) (int, string) {
		if r.Method != http.MethodGet || r.URL.Host != "association-fixture.invalid" || r.Header.Get("x-api-key") != "fixture-user-risk-admin-key" {
			t.Fatalf("enrichment issued non-authenticated-GET fixture request: %s %s", r.Method, r.URL)
		}
		if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > userRiskAssociationLookupTimeout {
			t.Fatal("enrichment request context is not bounded")
		}
		return handler(r)
	})
	station.rows[0][2] = ciphertext
	return service
}

const userRiskAssociationFixtureUsers = `{"code":0,"data":{"items":[{"id":7,"email":"one@example.com","created_at":"2026-10-18T03:00:00Z"},{"id":8,"email":"two@example.com","created_at":"2026-10-18T03:00:01Z"}],"pages":1}}`

func TestUserRiskAssociationLegacyLookupIsGETOnlyAndDoesNotMutateLogs(t *testing.T) {
	calls := 0
	service := userRiskAssociationService(t, func(r *http.Request) (int, string) {
		calls++
		switch r.URL.Path {
		case "/api/v1/admin/users":
			if r.URL.Query().Get("search") != "" || r.URL.Query().Get("sort_by") != "id" {
				t.Fatal("enrichment did not reuse complete existing user lookup")
			}
			return 200, userRiskAssociationFixtureUsers
		case "/api/v1/admin/audit-logs":
			if r.URL.Query().Get("action") != "auth.register" {
				t.Fatal("enrichment read non-registration audit data")
			}
			return 200, `{"code":0,"data":{"items":[{"id":1,"created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":200,"request_body":{"email":"one@example.com"}},{"id":2,"created_at":"2026-10-18T03:00:01Z","client_ip":"203.0.113.10","status_code":201,"request_body":{"email":"two@example.com"}}],"pages":1}}`
		default:
			t.Fatalf("unexpected association lookup: %s", r.URL)
			return 500, ""
		}
	})
	logs := []storage.RelayUserAutoDisableLog{
		{UserID: 7, ReasonsJSON: `[{"key":"registration_ip","score":25,"registration_ip":"203.0.113.99"}]`},
		{UserID: 7, ReasonsJSON: `[{"key":"registration_ip","score":25,"observed":2}]`},
		{UserID: 8, ReasonsJSON: `[{"key":"same_ip_concurrent","score":35,"observed":2}]`},
	}
	before := append([]storage.RelayUserAutoDisableLog(nil), logs...)
	ips, complete := service.UserAutoDisableLogRegistrationIPs(context.Background(), 3, logs)
	if !complete || !reflect.DeepEqual(ips, map[int64]string{7: "203.0.113.10", 8: "203.0.113.10"}) || calls != 2 {
		t.Fatalf("legacy IPs=%#v complete=%v calls=%d", ips, complete, calls)
	}
	if !reflect.DeepEqual(logs, before) {
		t.Fatal("read-time enrichment mutated persisted log snapshots")
	}
}

func TestUserRiskRegistrationAuditDetailsProvideExactEmailEvidence(t *testing.T) {
	createdAt := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
		if r.Method != http.MethodGet || r.URL.Host != "association-fixture.invalid" || r.Header.Get("x-api-key") != "fixture-user-risk-admin-key" {
			t.Fatalf("registration lookup issued unexpected request: %s %s", r.Method, r.URL)
		}
		if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > userRiskAssociationLookupTimeout {
			t.Fatal("registration lookup context is not bounded")
		}
		switch r.URL.Path {
		case "/api/v1/admin/audit-logs":
			if r.URL.Query().Get("page_size") != "200" || r.URL.Query().Get("action") != "auth.register" {
				t.Fatalf("registration audit pagination contract changed: %s", r.URL.RawQuery)
			}
			return 200, `{"code":0,"data":{"items":[{"id":11,"created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":201}],"pages":1}}`
		case "/api/v1/admin/audit-logs/11":
			return 200, `{"code":0,"data":{"id":11,"created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":201,"request_body":{"email":"ONE@example.com"}}}`
		default:
			t.Fatalf("unexpected registration audit request: %s", r.URL)
			return 500, ""
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), userRiskAssociationLookupTimeout)
	defer cancel()
	info, complete := service.registrationIPs(ctx, "https://association-fixture.invalid", "fixture-user-risk-admin-key", []remoteUser{{ID: 7, Email: "one@example.com", CreatedAt: createdAt}})
	item := info[7]
	if !complete || item.MatchStatus != "confirmed" || !item.ExactMatch || item.IP != "203.0.113.10" || !reflect.DeepEqual(item.AuditLogIDs, []int64{11}) {
		t.Fatalf("detail-backed registration evidence = %#v complete=%v", item, complete)
	}
}

func TestUserRiskRegistrationAuditDetailFetchUsesBoundedConcurrency(t *testing.T) {
	const detailCount = 24
	users := make([]remoteUser, detailCount)
	var list strings.Builder
	list.WriteString(`{"code":0,"data":{"items":[`)
	for index := range users {
		id := index + 1
		users[index] = remoteUser{ID: int64(id), Email: fmt.Sprintf("user-%d@example.com", id)}
		if index > 0 {
			list.WriteByte(',')
		}
		fmt.Fprintf(&list, `{"id":%d,"action":"auth.register","created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.50","status_code":201}`, id)
	}
	list.WriteString(`],"pages":1,"total":24}}`)
	var active, maximum atomic.Int32
	service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
		if r.URL.Path == "/api/v1/admin/audit-logs" {
			return http.StatusOK, list.String()
		}
		var id int
		if _, err := fmt.Sscanf(r.URL.Path, "/api/v1/admin/audit-logs/%d", &id); err != nil || id <= 0 || id > detailCount {
			t.Fatalf("unexpected audit detail path: %s", r.URL.Path)
		}
		current := active.Add(1)
		for {
			observed := maximum.Load()
			if observed >= current || maximum.CompareAndSwap(observed, current) {
				break
			}
		}
		time.Sleep(8 * time.Millisecond)
		active.Add(-1)
		return http.StatusOK, fmt.Sprintf(`{"code":0,"data":{"id":%d,"action":"auth.register","created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.50","status_code":201,"request_body":{"email":"user-%d@example.com"}}}`, id, id)
	})
	// This fixture verifies worker concurrency and evidence, not send pacing;
	// real-HTTP budget tests cover the production interval separately.
	service.adminReadInterval = time.Nanosecond
	scan := service.registrationIPsScan(context.Background(), "https://association-fixture.invalid", "fixture-user-risk-admin-key", users)
	if !scan.Complete || !scan.AuditSnapshotComplete {
		t.Fatalf("bounded detail scan failed to match complete fixture: complete=%v audit_complete=%v", scan.Complete, scan.AuditSnapshotComplete)
	}
	if maximum.Load() < 2 || maximum.Load() > 8 {
		t.Fatalf("detail fetch concurrency = %d, want 2..8", maximum.Load())
	}
}

func TestUserRiskRegistrationAuditDetailsRejectListDetailIPConflict(t *testing.T) {
	service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
		if r.Method != http.MethodGet || r.URL.Host != "association-fixture.invalid" || r.Header.Get("x-api-key") != "fixture-user-risk-admin-key" {
			t.Fatalf("registration lookup issued unexpected request: %s %s", r.Method, r.URL)
		}
		switch r.URL.Path {
		case "/api/v1/admin/audit-logs":
			return 200, `{"code":0,"data":{"items":[{"id":12,"created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":201}],"pages":1}}`
		case "/api/v1/admin/audit-logs/12":
			return 200, `{"code":0,"data":{"id":12,"created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.11","status_code":201,"request_body":{"email":"one@example.com"}}}`
		default:
			t.Fatalf("unexpected registration audit request: %s", r.URL)
			return 500, ""
		}
	})
	info, complete := service.registrationIPs(context.Background(), "https://association-fixture.invalid", "fixture-user-risk-admin-key", []remoteUser{{ID: 7, Email: "one@example.com"}})
	if complete || info[7].MatchStatus != "source_conflict" || info[7].ExactMatch || info[7].IP != "" {
		t.Fatalf("list/detail IP conflict was accepted: %#v complete=%v", info[7], complete)
	}
}

func TestUserRiskRegistrationAuditCompletenessIsIndependentOfUserMatches(t *testing.T) {
	service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
		if r.URL.Path != "/api/v1/admin/audit-logs" {
			t.Fatalf("unexpected registration audit request: %s", r.URL)
		}
		return 200, `{"code":0,"data":{"items":[{"id":21,"action":"auth.register","created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":201,"request_body":{"email":"one@example.com"}}],"pages":1,"total":1}}`
	})
	scan := service.registrationIPsScan(context.Background(), "https://association-fixture.invalid", "fixture-user-risk-admin-key", []remoteUser{
		{ID: 7, Email: "one@example.com"},
		{ID: 8, Email: "no-registration@example.com"},
	})
	if scan.Complete || !scan.AuditSnapshotComplete {
		t.Fatalf("user matching and audit coverage were conflated: complete=%v audit_complete=%v", scan.Complete, scan.AuditSnapshotComplete)
	}
	if item := scan.Info[7]; item.MatchStatus != "confirmed" || !item.ExactMatch {
		t.Fatalf("precise complete-snapshot evidence was lost: %#v", item)
	}
}

func TestUserRiskRegistrationAuditDetailFailureHonorsRetryAfter(t *testing.T) {
	retryAt := time.Now().UTC().Add(time.Minute)
	service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
		if r.URL.Path != "/api/v1/admin/audit-logs" {
			t.Fatalf("detail retry was not suppressed: %s", r.URL)
		}
		return http.StatusOK, `{"code":0,"data":{"items":[{"id":55,"action":"auth.register","created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.50","status_code":201}],"pages":1,"total":1}}`
	})
	scan := service.registrationIPsScanWithCache(context.Background(), "https://association-fixture.invalid", "fixture-user-risk-admin-key", []remoteUser{{ID: 7, Email: "one@example.com"}}, []storage.RelayRegistrationAuditEvidence{{AuditLogID: 55, MatchStatus: "detail_unavailable", RetryAfter: &retryAt, LastErrorCode: "detail_fetch_failed"}})
	if scan.Complete || scan.AuditSnapshotComplete {
		t.Fatalf("retry-suppressed detail was not fail-closed: %#v", scan)
	}
}

func TestUserRiskRegistrationAuditIncompleteCoverageInvalidatesMatches(t *testing.T) {
	service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
		if r.URL.Path != "/api/v1/admin/audit-logs" {
			t.Fatalf("unexpected registration audit request: %s", r.URL)
		}
		return 200, `{"code":0,"data":{"items":[{"id":22,"action":"auth.register","created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":201,"request_body":{"email":"one@example.com"}}],"pages":101,"total":20200}}`
	})
	scan := service.registrationIPsScan(context.Background(), "https://association-fixture.invalid", "fixture-user-risk-admin-key", []remoteUser{{ID: 7, Email: "one@example.com"}})
	if scan.Complete || scan.AuditSnapshotComplete || scan.Info[7].ExactMatch || scan.Info[7].IP != "" || scan.Info[7].MatchStatus != "incomplete_scan" {
		t.Fatalf("incomplete audit coverage produced trusted evidence: scan=%#v", scan)
	}
}

func TestUserRiskRegistrationAuditConflictTaintsOtherMatchesForSameUser(t *testing.T) {
	service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/v1/admin/audit-logs":
			return 200, `{"code":0,"data":{"items":[{"id":31,"action":"auth.register","created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":201},{"id":32,"action":"auth.register","created_at":"2026-10-18T03:01:00Z","client_ip":"203.0.113.10","status_code":201,"request_body":{"email":"one@example.com"}}],"pages":1,"total":2}}`
		case "/api/v1/admin/audit-logs/31":
			return 200, `{"code":0,"data":{"id":31,"action":"auth.rotate","created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":403,"request_body":{"email":"one@example.com"}}}`
		default:
			t.Fatalf("unexpected registration audit request: %s", r.URL)
			return 500, ""
		}
	})
	scan := service.registrationIPsScan(context.Background(), "https://association-fixture.invalid", "fixture-user-risk-admin-key", []remoteUser{{ID: 7, Email: "one@example.com"}})
	if scan.Complete || !scan.AuditSnapshotComplete || scan.Info[7].ExactMatch || scan.Info[7].MatchStatus != "source_conflict" {
		t.Fatalf("conflicting source was masked by a valid audit: %#v", scan)
	}
}

func TestRegistrationIPsFromCacheRequiresFreshCompleteExactSnapshot(t *testing.T) {
	stationID := uint(5)
	apiKey := "fixture-user-risk-admin-key"
	now := time.Date(2026, 10, 18, 3, 0, 0, 0, time.UTC)
	users := []remoteUser{{ID: 7, Email: "one@example.com"}, {ID: 8, Email: "two@example.com"}}
	rows := []storage.RelayRegistrationAuditEvidence{
		{RelayStationID: stationID, AuditLogID: 0, MatchStatus: "scan", ScanComplete: true, LastSeenAt: now},
		{RelayStationID: stationID, AuditLogID: 101, Action: "auth.register", AuditCreatedAt: now, StatusCode: 201, ClientIP: "203.0.113.50", MatchedUserID: 7, MatchStatus: "confirmed", EmailFingerprint: registrationAuditEmailFingerprint(stationID, apiKey, users[0].Email), ScanComplete: true},
		{RelayStationID: stationID, AuditLogID: 102, Action: "auth.register", AuditCreatedAt: now.Add(time.Second), StatusCode: 201, ClientIP: "203.0.113.50", MatchedUserID: 8, MatchStatus: "confirmed", EmailFingerprint: registrationAuditEmailFingerprint(stationID, apiKey, users[1].Email), ScanComplete: true},
		{RelayStationID: stationID, AuditLogID: 103, Action: "auth.register", AuditCreatedAt: now, StatusCode: 400, MatchStatus: "unsuccessful", EmailFingerprint: registrationAuditEmailFingerprint(stationID, apiKey, users[0].Email), ScanComplete: true},
	}
	info, ok := registrationIPsFromCache(stationID, apiKey, users, rows, now)
	if !ok || len(info) != 2 || info[7].IP != "203.0.113.50" || info[7].Count != 2 || info[7].BurstCount != 2 || len(info[7].AuditLogIDs) != 1 {
		t.Fatalf("fresh exact cache was not reused: ok=%v info=%+v", ok, info)
	}
	if _, ok := registrationIPsFromCache(stationID, apiKey, users, rows, now.Add(registrationAuditCacheReuseTTL+time.Second)); ok {
		t.Fatal("stale cache was reused")
	}
	if _, ok := registrationIPsFromCache(stationID+1, apiKey, users, rows, now); ok {
		t.Fatal("cross-station cache was reused")
	}
	changedEmail := append([]remoteUser(nil), users...)
	changedEmail[0].Email = "renamed@example.com"
	if _, ok := registrationIPsFromCache(stationID, apiKey, changedEmail, rows, now); ok {
		t.Fatal("cache was reused after the exact account email changed")
	}
	incomplete := append([]storage.RelayRegistrationAuditEvidence(nil), rows...)
	incomplete[0].ScanComplete = false
	if _, ok := registrationIPsFromCache(stationID, apiKey, users, incomplete, now); ok {
		t.Fatal("incomplete cache watermark was reused")
	}
	conflicted := append([]storage.RelayRegistrationAuditEvidence(nil), rows...)
	conflicted[1].MatchStatus = "source_conflict"
	if _, ok := registrationIPsFromCache(stationID, apiKey, users, conflicted, now); ok {
		t.Fatal("conflicted audit cache was reused")
	}
}

func TestRegistrationIPsForStationReusesFreshCacheWithoutRemoteAuditRead(t *testing.T) {
	stationID := uint(5)
	apiKey := "fixture-user-risk-admin-key"
	now := time.Now().UTC().Truncate(time.Microsecond)
	user := remoteUser{ID: 7, Email: "one@example.com"}
	columns := []string{"id", "relay_station_id", "audit_log_id", "action", "audit_created_at", "status_code", "client_ip", "matched_user_id", "match_status", "email_fingerprint", "scan_complete", "detail_fetched_at", "last_seen_at", "retry_after", "last_error_code", "created_at", "updated_at"}
	cacheRows := [][]driver.Value{
		{int64(1), int64(stationID), int64(0), "scan", now, int64(0), "", int64(0), "scan", "", true, nil, now, nil, "", now, now},
		{int64(2), int64(stationID), int64(101), "auth.register", now, int64(201), "203.0.113.50", int64(user.ID), "confirmed", registrationAuditEmailFingerprint(stationID, apiKey, user.Email), true, now, now, nil, "", now, now},
	}
	steps := []degradationRunSQLStep{{
		contains: `FROM "relay_registration_audit_evidence"`,
		columns:  columns,
		rows:     cacheRows,
		check: func(_ context.Context, query string, args []driver.NamedValue) {
			if !strings.Contains(query, `CASE WHEN audit_log_id = 0`) || len(args) != 2 || args[0].Value != int64(stationID) || args[1].Value != int64(20001) {
				t.Fatalf("cache read is not station-scoped/bounded or watermark-first: SQL=%s args=%+v", query, args)
			}
		},
	}}
	service, _ := userRiskWhitelistFixture(t, steps, func(r *http.Request) (int, string) {
		t.Fatalf("fresh complete cache unexpectedly called remote audit endpoint: %s", r.URL)
		return http.StatusInternalServerError, ""
	})
	info, complete, actionComplete := service.registrationIPsForStation(context.Background(), stationID, "https://association-fixture.invalid", apiKey, []remoteUser{user})
	if !complete || actionComplete || info[user.ID].MatchStatus != "confirmed" || info[user.ID].IP != "203.0.113.50" {
		t.Fatalf("fresh cache should be score-only: complete=%v actionComplete=%v info=%+v", complete, actionComplete, info)
	}
}

func TestUserAssociationEvidenceRequiresConfirmedSource(t *testing.T) {
	evidence, versioned := ParseUserAssociationEvidence(`{"version":1,"status":"complete","registration":{"ip":"203.0.113.10"},"concurrent_user_ids":[8],"sources":[]}`, nil)
	// A nonempty versioned snapshot without proof is malformed, not an empty
	// legacy snapshot. Preserve the unavailable marker so clients cannot fall
	// back to historical reasons and manufacture an association edge.
	if !versioned || evidence.Registration != nil || len(evidence.ConcurrentUserIDs) != 0 || evidence.Status != "unavailable" {
		t.Fatalf("unconfirmed association source accepted: %#v versioned=%v", evidence, versioned)
	}
}

func TestUserRiskAssociationLegacyLookupMissingEvidenceStaysIncomplete(t *testing.T) {
	for _, tc := range []struct {
		name, audits string
		want         map[int64]string
	}{
		{"no audit", `[]`, map[int64]string{}},
		{"time-neighbor only", `[{"id":1,"created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":200}]`, map[int64]string{}},
		{"malformed IP", `[{"id":1,"created_at":"2026-10-18T03:00:00Z","client_ip":"unknown","status_code":200,"request_body":{"email":"one@example.com"}}]`, map[int64]string{}},
		{"partial precise evidence", `[{"id":1,"created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":200,"request_body":{"email":"one@example.com"}}]`, map[int64]string{7: "203.0.113.10"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := userRiskAssociationService(t, func(r *http.Request) (int, string) {
				if r.URL.Path == "/api/v1/admin/users" {
					return 200, userRiskAssociationFixtureUsers
				}
				if strings.HasPrefix(r.URL.Path, "/api/v1/admin/audit-logs/") {
					return 200, `{"code":0,"data":{"id":1,"created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":200}}`
				}
				if r.URL.Path != "/api/v1/admin/audit-logs" {
					t.Fatalf("unexpected GET %s", r.URL)
				}
				return 200, fmt.Sprintf(`{"code":0,"data":{"items":%s,"pages":1}}`, tc.audits)
			})
			logs := []storage.RelayUserAutoDisableLog{{UserID: 7, ReasonsJSON: `[]`}, {UserID: 8, ReasonsJSON: `[]`}}
			ips, complete := service.UserAutoDisableLogRegistrationIPs(context.Background(), 3, logs)
			if complete || !reflect.DeepEqual(ips, tc.want) {
				t.Fatalf("IPs=%#v complete=%v", ips, complete)
			}
		})
	}
}

func TestUserRiskAssociationLegacyLookupReportsIncompleteAuditPagination(t *testing.T) {
	auditCalls := 0
	service := userRiskAssociationService(t, func(r *http.Request) (int, string) {
		if r.URL.Path == "/api/v1/admin/users" {
			return 200, userRiskAssociationFixtureUsers
		}
		if r.URL.Path != "/api/v1/admin/audit-logs" {
			t.Fatalf("unexpected GET: %s", r.URL)
		}
		auditCalls++
		return 200, `{"code":0,"data":{"items":[{"id":1,"created_at":"2026-10-18T03:00:00Z","client_ip":"203.0.113.10","status_code":200,"request_body":{"email":"one@example.com"}}],"pages":101}}`
	})
	// Verify the exact pagination cap and fail-closed evidence independently of
	// send pacing, which is covered by real-HTTP budget tests.
	service.adminReadInterval = time.Nanosecond
	ips, complete := service.UserAutoDisableLogRegistrationIPs(context.Background(), 3, []storage.RelayUserAutoDisableLog{{UserID: 7, ReasonsJSON: `[]`}})
	if complete || len(ips) != 0 || auditCalls != 100 {
		t.Fatalf("truncated audit scan exposed evidence: IPs=%#v complete=%v calls=%d", ips, complete, auditCalls)
	}
}

func TestUserRiskAssociationLegacyLookupFailuresDoNotBlockHistory(t *testing.T) {
	for _, stage := range []string{"users", "audit", "timeout"} {
		t.Run(stage, func(t *testing.T) {
			calls := 0
			service := userRiskAssociationService(t, func(r *http.Request) (int, string) {
				calls++
				if stage == "timeout" {
					<-r.Context().Done()
					return 504, `{}`
				}
				if stage == "users" || r.URL.Path == "/api/v1/admin/audit-logs" {
					return 503, `{}`
				}
				return 200, userRiskAssociationFixtureUsers
			})
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			started := time.Now()
			ips, complete := service.UserAutoDisableLogRegistrationIPs(ctx, 3, []storage.RelayUserAutoDisableLog{{UserID: 7, ReasonsJSON: `[]`}})
			if complete || len(ips) != 0 || calls == 0 || time.Since(started) > time.Second {
				t.Fatalf("IPs=%#v complete=%v calls=%d elapsed=%s", ips, complete, calls, time.Since(started))
			}
		})
	}
	t.Run("station unavailable", func(t *testing.T) {
		repo, _ := newDegradationRunSQL(t, degradationRunSQLStep{contains: `FROM "relay_stations"`, err: errors.New("offline station read failure")})
		service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) { t.Fatalf("unexpected HTTP: %s", r.URL); return 500, "" })
		service.stations = repo
		if ips, complete := service.UserAutoDisableLogRegistrationIPs(context.Background(), 3, []storage.RelayUserAutoDisableLog{{UserID: 7}}); complete || len(ips) != 0 {
			t.Fatalf("IPs=%v complete=%v", ips, complete)
		}
	})
}

func TestUserRiskAssociationSnapshotCompleteAndEmptyHistorySkipLookup(t *testing.T) {
	for _, logs := range [][]storage.RelayUserAutoDisableLog{
		nil,
		{},
		{{UserID: 7, ReasonsJSON: `[{"key":"registration_ip","score":25,"registration_ip":"203.0.113.10"}]`}, {UserID: 7, ReasonsJSON: `[{"key":"registration_ip","score":25,"registration_ip":"203.0.113.11"}]`}},
	} {
		service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
			t.Fatalf("snapshot-complete history triggered %s", r.URL)
			return 500, ""
		})
		ips, complete := service.UserAutoDisableLogRegistrationIPs(context.Background(), 3, logs)
		if !complete || len(ips) != 0 {
			t.Fatalf("no-lookup IPs=%v complete=%v", ips, complete)
		}
	}
}

func TestUserRiskAssociationSuccessfulDisablePersistsEvidence(t *testing.T) {
	candidate := remoteUser{ID: 7, Email: "listing.a1234@gmail.com", Role: "user", Status: "active", CreatedAt: time.Now().Add(-48 * time.Hour)}
	current := candidate
	current.Email, current.Username = "current.b2345@gmail.com", "current-fixture-user"
	config := DefaultUserRiskConfig()
	config.AutoDisableEnabled = true
	config.AutoDisableThreshold = 10
	observation := evaluateUserRisk(candidate, registrationIPInfo{IP: "203.0.113.10", Count: 2, ExactMatch: true, SourceVerified: true}, UserUsageStats{}, userRiskSignals{Complete: true, SameIPConcurrentUsers: map[int64]int{7: 2}, SameIPRelatedUserIDs: map[int64][]int64{7: {8}}}, config)
	if observation.Score != 70 || UserRiskRegistrationIP(observation.Details) == "" || observation.Associations.Registration != nil || len(observation.Associations.ConcurrentUserIDs) != 0 {
		t.Fatalf("fixture must contain observation-only edges and points: %+v", observation)
	}
	requests, logs := 0, 0
	service, ciphertext := userRiskWhitelistFixture(t, []degradationRunSQLStep{userRiskWhitelistLogInsert(t, 3, current, 10, config.AutoDisableThreshold, func() {
		if requests != 1 {
			t.Fatal("snapshot saved before successful disable")
		}
		logs++
	})}, func(r *http.Request) (int, string) {
		if r.Method == http.MethodGet {
			checkUserRiskActionRead(t, r, "association-fixture.invalid", current.ID)
			return http.StatusOK, userRiskActionEnvelope(t, current)
		}
		requests++
		checkUserRiskWhitelistDisableRequest(t, r, "association-fixture.invalid", current.ID)
		return http.StatusOK, `{"code":0,"data":{}}`
	})
	station := &storage.RelayStation{ID: 3, BaseURL: "https://association-fixture.invalid", APIKeyCipher: ciphertext}
	if err := service.autoDisableRiskUsers(context.Background(), 3, station, []remoteUser{candidate}, config, true); err != nil {
		t.Fatal(err)
	}
	if requests != 1 || logs != 1 {
		t.Fatalf("got %d PUTs and %d successful logs, want one each", requests, logs)
	}
}
