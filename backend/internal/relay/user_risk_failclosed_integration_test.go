package relay

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

const riskActionFixtureHost = "risk-fixture.invalid"

// The real action entry point uses a scripted SQL driver and a transport
// without a socket. Each case explicitly allows its only possible history write.
func userRiskActionStation(t *testing.T, rawConfig string, handler func(*http.Request) (int, string), history ...degradationRunSQLStep) *Service {
	t.Helper()
	read := userRiskWhitelistStationRead(t, 1, rawConfig)
	read.columns = []string{"id", "base_url", "api_key_cipher", "user_risk_config_json"}
	read.rows = [][]driver.Value{{int64(1), "https://" + riskActionFixtureHost, "", rawConfig}}
	service, ciphertext := userRiskWhitelistFixture(t, append([]degradationRunSQLStep{read}, history...), func(r *http.Request) (int, string) {
		if r.URL.Host != riskActionFixtureHost || r.Header.Get("x-api-key") != "fixture-user-risk-admin-key" {
			t.Fatalf("unexpected station or authentication on fixture request %s", r.URL.Path)
		}
		return handler(r)
	})
	read.rows[0][2] = ciphertext
	return service
}

func userRiskActionConfigJSON(t *testing.T, config UserRiskConfig) string {
	t.Helper()
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func userRiskActionCandidatePage(t *testing.T, r *http.Request, users []remoteUser, page, pages, total int) (int, string) {
	t.Helper()
	if r.Method != http.MethodGet || r.URL.Path != "/api/v1/admin/users" || r.URL.Query().Get("page") != fmt.Sprint(page) && page != 0 {
		t.Fatalf("unexpected candidate list request %s %s", r.Method, r.URL.RequestURI())
	}
	return http.StatusOK, userRiskActionEnvelope(t, remoteUserPage{Items: users, Total: total, Page: page, Pages: pages, PageSize: 500})
}

func TestUserRiskAutoDisableRejectsUnverifiedContributorsEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		threshold, weight, observed int
		peerVerified, wantAction    bool
	}{
		{"email independently meets threshold", 10, 10, 35, false, true},
		{"unverified peer cannot make 10 points reach 35", 35, 10, 35, false, false},
		{"source verified registration alone lacks subject binding", 25, 0, 25, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := DefaultUserRiskConfig()
			config.AutoDisableEnabled = true
			config.AutoDisableThreshold = tc.threshold
			config.SuspiciousEmailWeight = tc.weight
			config.AutoDisableWhitelistUserIDs = []int64{2}
			at := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
			users := []remoteUser{
				{ID: 1, Email: "one.a1234@gmail.com", Role: "user", Status: "active", CreatedAt: at},
				{ID: 2, Email: "other@example.invalid", Role: "user", Status: "active", CreatedAt: at},
			}
			audit := func(user remoteUser, includeEmail bool) map[string]any {
				row := map[string]any{"id": 10 + user.ID, "action": "auth.register", "created_at": at, "status_code": 201, "client_ip": "203.0.113.20"}
				if includeEmail {
					row["request_body"] = map[string]string{"email": user.Email}
				}
				return row
			}
			observationService, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
				if r.Method != http.MethodGet || r.URL.Host != riskActionFixtureHost {
					t.Fatalf("unexpected observation request %s %s", r.Method, r.URL.Path)
				}
				switch r.URL.Path {
				case "/api/v1/admin/audit-logs":
					return http.StatusOK, userRiskActionEnvelope(t, map[string]any{
						"items": []any{audit(users[0], false), audit(users[1], !tc.peerVerified)}, "page": 1, "pages": 1, "total": 2,
					})
				case "/api/v1/admin/audit-logs/11":
					return http.StatusOK, userRiskActionEnvelope(t, audit(users[0], true))
				case "/api/v1/admin/audit-logs/12":
					if tc.peerVerified {
						return http.StatusOK, userRiskActionEnvelope(t, audit(users[1], true))
					}
				}
				t.Fatalf("unexpected observation path %s", r.URL.Path)
				return http.StatusInternalServerError, ""
			})
			scan := observationService.registrationIPsScan(context.Background(), "https://"+riskActionFixtureHost, "observation-fixture-key", users)
			if scan.Info[1].Count != 2 || !scan.Info[1].SourceVerified || scan.Info[2].SourceVerified != tc.peerVerified {
				t.Fatalf("fixture must expose the actual mixed or source-verified registration aggregate: %+v", scan.Info)
			}
			observed := evaluateUserRisk(users[0], scan.Info[1], UserUsageStats{}, userRiskSignals{Complete: true}, config)
			if observed.Score != tc.observed || observed.Associations.Status != "partial" || observed.Associations.Registration != nil {
				t.Fatalf("unexpected observation score or identity promotion: %+v", observed)
			}
			if got := evaluateUserRiskForAction(users[0], config).Score; got != tc.weight {
				t.Fatalf("action score = %d, want %d", got, tc.weight)
			}

			lists, reads, puts, logs := 0, 0, 0, 0
			var history []degradationRunSQLStep
			if tc.wantAction {
				history = append(history, userRiskWhitelistLogInsert(t, 1, users[0], tc.weight, tc.threshold, func() {
					if puts != 1 || reads != 1 {
						t.Fatal("history created before the confirmed action")
					}
					logs++
				}))
			}
			service := userRiskActionStation(t, userRiskActionConfigJSON(t, config), func(r *http.Request) (int, string) {
				if r.URL.Path == "/api/v1/admin/users" {
					lists++
					return userRiskActionCandidatePage(t, r, users, 1, 1, len(users))
				}
				if !tc.wantAction {
					t.Fatalf("action exceeded its verified score or accessed observation data: %s %s", r.Method, r.URL.Path)
				}
				if r.Method == http.MethodGet {
					checkUserRiskActionRead(t, r, riskActionFixtureHost, users[0].ID)
					reads++
					return http.StatusOK, userRiskActionEnvelope(t, users[0])
				}
				checkUserRiskWhitelistDisableRequest(t, r, riskActionFixtureHost, users[0].ID)
				puts++
				return http.StatusOK, `{"code":0,"data":{}}`
			}, history...)
			if err := service.EvaluateUserRisks(context.Background(), 1); err != nil {
				t.Fatal(err)
			}
			want := 0
			if tc.wantAction {
				want = 1
			}
			if lists != 1 || reads != want || puts != want || logs != want {
				t.Fatalf("unexpected effects: list=%d detail=%d PUT=%d history=%d", lists, reads, puts, logs)
			}
		})
	}
}

func TestUserRiskAutoDisableActionRequiresValidCandidatePageAndPolicy(t *testing.T) {
	const usablePolicy = `{"auto_disable_enabled":true,"auto_disable_threshold":10}`
	user := remoteUser{ID: 7, Email: "one.a1234@gmail.com", Role: "user", Status: "active"}
	oversized := user
	oversized.ID = userRiskMaxWhitelistUserID + 1
	for _, tc := range []struct {
		name, policy  string
		users         []remoteUser
		page, total   int
		wantErr       bool
		wantListReads int
	}{
		{"disabled", `{"auto_disable_enabled":false}`, nil, 0, 0, false, 0},
		{"default threshold stays above default email weight", `{"auto_disable_enabled":true}`, []remoteUser{user}, 1, 1, false, 1},
		{"malformed policy", `{"auto_disable_enabled":true,"auto_disable_whitelist_user_ids":"7"}`, nil, 0, 0, false, 0},
		{"duplicate whitelist", `{"auto_disable_enabled":true,"auto_disable_threshold":10,"auto_disable_whitelist_user_ids":[7],"auto_disable_whitelist_user_ids":[]}`, nil, 0, 0, true, 0},
		{"aliased whitelist", `{"auto_disable_enabled":true,"auto_disable_threshold":10,"auto_disable_whitelist_user_ids":[7],"AUTO_DISABLE_WHITELIST_USER_IDS":[]}`, nil, 0, 0, true, 0},
		{"missing page number", usablePolicy, []remoteUser{user}, 0, 1, true, 1},
		{"unproven count", usablePolicy, []remoteUser{user}, 1, 2, true, 1},
		{"duplicate candidate", usablePolicy, []remoteUser{user, user}, 1, 2, true, 1},
		{"unsafe candidate ID", usablePolicy, []remoteUser{oversized}, 1, 1, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lists := 0
			service := userRiskActionStation(t, tc.policy, func(r *http.Request) (int, string) {
				lists++
				if lists > tc.wantListReads {
					t.Fatalf("unexpected action request %s %s", r.Method, r.URL.Path)
				}
				return userRiskActionCandidatePage(t, r, tc.users, tc.page, 1, tc.total)
			})
			err := service.EvaluateUserRisks(context.Background(), 1)
			if tc.wantErr && !errors.Is(err, errRiskDataIncomplete) || !tc.wantErr && err != nil || lists != tc.wantListReads {
				t.Fatalf("candidate guard returned err=%v list=%d, want incomplete=%v list=%d", err, lists, tc.wantErr, tc.wantListReads)
			}
		})
	}
}

func TestUserRiskAutoDisableRechecksCurrentTarget(t *testing.T) {
	const policy = `{"auto_disable_enabled":true,"auto_disable_threshold":10}`
	user := remoteUser{ID: 7, Email: "one.a1234@gmail.com", Role: "user", Status: "active"}
	const fields = `"email":"one.a1234@gmail.com","role":"user","status":"active"`
	const undeleted = `,"deleted_at":null`
	for _, tc := range []struct {
		name, data  string
		wantErr     bool
		wantActions int
	}{
		{"changed email", `{"id":7,"email":"changed@example.invalid","role":"user","status":"active"` + undeleted + `}`, false, 0},
		{"malformed email", `{"id":7,"email":"one..a1234@gmail.com","role":"user","status":"active"` + undeleted + `}`, false, 0},
		{"now administrator", `{"id":7,"email":"one.a1234@gmail.com","role":"admin","status":"active"` + undeleted + `}`, false, 0},
		{"unknown role", `{"id":7,"email":"one.a1234@gmail.com","role":"unknown","status":"active"` + undeleted + `}`, false, 0},
		{"now disabled", `{"id":7,"email":"one.a1234@gmail.com","role":"user","status":"disabled"` + undeleted + `}`, false, 0},
		{"missing deletion state", `{"id":7,` + fields + `}`, true, 0},
		{"explicitly undeleted", `{"id":7,` + fields + undeleted + `}`, false, 1},
		{"now deleted", `{"id":7,` + fields + `,"deleted_at":"2026-10-18T03:00:00Z"}`, false, 0},
		{"wrong ID", `{"id":8,` + fields + undeleted + `}`, true, 0},
		{"missing ID", `{` + fields + undeleted + `}`, true, 0},
		{"duplicate ID", `{"id":8,"id":7,` + fields + undeleted + `}`, true, 0},
		{"aliased role", `{"id":7,` + fields + `,"ROLE":"user"` + undeleted + `}`, true, 0},
		{"null email", `{"id":7,"email":null,"role":"user","status":"active"` + undeleted + `}`, true, 0},
		{"missing status", `{"id":7,"email":"one.a1234@gmail.com","role":"user"` + undeleted + `}`, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads, puts, logs := 0, 0, 0
			var history []degradationRunSQLStep
			if tc.wantActions == 1 {
				history = append(history, userRiskWhitelistLogInsert(t, 1, user, 10, 10, func() {
					if puts != 1 {
						t.Fatal("history created before the confirmed action")
					}
					logs++
				}))
			}
			service := userRiskActionStation(t, policy, func(r *http.Request) (int, string) {
				if r.URL.Path == "/api/v1/admin/users" {
					return userRiskActionCandidatePage(t, r, []remoteUser{user}, 1, 1, 1)
				}
				if r.Method == http.MethodPut {
					if tc.wantActions != 1 || reads != 1 {
						t.Fatal("unexpected action without a qualifying current target")
					}
					checkUserRiskWhitelistDisableRequest(t, r, riskActionFixtureHost, user.ID)
					puts++
					return http.StatusOK, `{"code":0,"data":{}}`
				}
				checkUserRiskActionRead(t, r, riskActionFixtureHost, user.ID)
				reads++
				return http.StatusOK, `{"code":0,"data":` + tc.data + `}`
			}, history...)
			err := service.EvaluateUserRisks(context.Background(), 1)
			if tc.wantErr && !errors.Is(err, errRiskDataIncomplete) || !tc.wantErr && err != nil {
				t.Fatalf("target guard returned err=%v, want incomplete=%v", err, tc.wantErr)
			}
			if reads != 1 || puts != tc.wantActions || logs != tc.wantActions {
				t.Fatalf("unexpected effects: detail=%d PUT=%d history=%d, want one detail and %d each PUT/history", reads, puts, logs, tc.wantActions)
			}
		})
	}
}

func TestUserRiskAutoDisableNoHistoryWithoutExplicitSuccess(t *testing.T) {
	const policy = `{"auto_disable_enabled":true,"auto_disable_threshold":10}`
	user := remoteUser{ID: 7, Email: "one.a1234@gmail.com", Role: "user", Status: "active"}
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"missing code", `{"data":{}}`, http.StatusOK},
		{"null code", `{"code":null}`, http.StatusOK},
		{"duplicate code", `{"code":1,"code":0}`, http.StatusOK},
		{"alias code", `{"CODE":0}`, http.StatusOK},
		{"remote error", `{"code":1,"message":"private-fixture-value"}`, http.StatusOK},
		{"async accepted", `{"code":0}`, http.StatusAccepted},
		{"server error", `{"code":0}`, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			puts := 0
			service := userRiskActionStation(t, policy, func(r *http.Request) (int, string) {
				if r.URL.Path == "/api/v1/admin/users" {
					return userRiskActionCandidatePage(t, r, []remoteUser{user}, 1, 1, 1)
				}
				if r.Method == http.MethodGet {
					checkUserRiskActionRead(t, r, riskActionFixtureHost, user.ID)
					return http.StatusOK, userRiskActionEnvelope(t, user)
				}
				checkUserRiskWhitelistDisableRequest(t, r, riskActionFixtureHost, user.ID)
				puts++
				return tc.status, tc.body
			})
			err := service.EvaluateUserRisks(context.Background(), 1)
			if err == nil || !strings.Contains(err.Error(), "未获成功确认") || strings.Contains(err.Error(), "private-fixture-value") || puts != 1 {
				t.Fatalf("unexpected unconfirmed action result: err=%v PUT=%d", err, puts)
			}
		})
	}
}

// Page and source checks remain meaningful for the observation scan.
func TestRegistrationAuditPageAndSourceCompleteness(t *testing.T) {
	const listItem = `{"id":11,"action":"auth.register","created_at":"2026-10-18T03:00:00Z","status_code":201,"client_ip":"203.0.113.20"}`
	const detail = `{"code":0,"data":{"id":11,"action":"auth.register","created_at":"2026-10-18T03:00:00Z","status_code":201,"client_ip":"203.0.113.20","request_body":{"email":"fixture@example.invalid"}}}`
	for _, tc := range []struct {
		name, list, detail string
		wantAction         bool
	}{
		{"complete single page", `{"code":0,"data":{"items":[` + listItem + `],"page":1,"pages":1,"total":1}}`, detail, true},
		{"missing page metadata", `{"code":0,"data":{"items":[` + listItem + `],"pages":1,"total":1}}`, detail, false},
		{"count mismatch", `{"code":0,"data":{"items":[` + listItem + `],"page":1,"pages":1,"total":2}}`, detail, false},
		{"duplicate audit ID", `{"code":0,"data":{"items":[` + listItem + `,` + listItem + `],"page":1,"pages":1,"total":2}}`, detail, false},
		{"list body without verified detail", `{"code":0,"data":{"items":[{"id":11,"action":"auth.register","created_at":"2026-10-18T03:00:00Z","status_code":201,"client_ip":"203.0.113.20","request_body":{"email":"fixture@example.invalid"}}],"page":1,"pages":1,"total":1}}`, "", false},
		{"mismatched detail ID", `{"code":0,"data":{"items":[` + listItem + `],"page":1,"pages":1,"total":1}}`, `{"code":0,"data":{"id":12,"action":"auth.register","created_at":"2026-10-18T03:00:00Z","status_code":201,"client_ip":"203.0.113.20","request_body":{"email":"fixture@example.invalid"}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, _ := userRiskWhitelistFixture(t, nil, func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case "/api/v1/admin/audit-logs":
					return http.StatusOK, tc.list
				case "/api/v1/admin/audit-logs/11":
					if tc.detail == "" {
						t.Fatal("unexpected detail request")
					}
					return http.StatusOK, tc.detail
				default:
					t.Fatalf("unexpected fixture path: %s", r.URL.Path)
					return http.StatusInternalServerError, ""
				}
			})
			users := []remoteUser{{ID: 7, Email: "fixture@example.invalid"}}
			scan := service.registrationIPsScan(context.Background(), "https://association-fixture.invalid", "fixture-key", users)
			if scan.ActionComplete != tc.wantAction {
				t.Fatalf("action completeness = %v, want %v", scan.ActionComplete, tc.wantAction)
			}
			evidence := associationEvidenceForRisk(users[0], scan.Info[7], userRiskSignals{Complete: true}, DefaultUserRiskConfig())
			if evidence.Registration != nil || len(evidence.ConcurrentUserIDs) != 0 {
				t.Fatal("source and page metadata supplied an unproven association")
			}
		})
	}
}
