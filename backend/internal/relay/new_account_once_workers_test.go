package relay

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/guliansheng/gateway-ops/internal/storage"
)

func onceQualityFixture(platform, method string) storage.AccountDegradationTask {
	c := storage.DefaultAccountDegradationConfig()
	c.Method, c.Model, c.Protocol, c.HistoryLimit = method, "gpt-once", "auto", 7
	if platform == "anthropic" {
		c.Model = "claude-once"
	}
	if method != "candy" {
		c.JudgeModel = "selected-judge"
	}
	raw, _ := json.Marshal(c)
	return storage.AccountDegradationTask{ID: 5, StationID: 1, AccountExternalID: 11, AccountPlatform: platform, Model: c.Model, Protocol: c.Protocol, TemplateJSON: string(raw), Status: "running"}
}
func onceQualityClaimSteps(task *storage.AccountDegradationTask) []degradationRunSQLStep {
	steps := []degradationRunSQLStep{{contains: `UPDATE "account_degradation_tasks"`}, {contains: `FROM "account_degradation_tasks"`, columns: []string{"id", "station_id", "account_external_id", "account_platform", "model", "protocol", "template_json", "status"}}}
	if task != nil {
		steps[1].rows = [][]driver.Value{{int64(task.ID), int64(task.StationID), task.AccountExternalID, task.AccountPlatform, task.Model, task.Protocol, task.TemplateJSON, "pending"}}
		steps = append(steps, degradationRunSQLStep{contains: `UPDATE "account_degradation_tasks"`})
	}
	return steps
}
func onceQualityAllowedSteps(task storage.AccountDegradationTask, enabled bool, platform, auth string) []degradationRunSQLStep {
	// Later template edits must not retarget an already authorized once task.
	c := storage.DefaultNewAccountTestsConfig()
	p := c.Profiles[task.AccountPlatform]
	p.DegradationEnabled = true
	p.Degradation.Model = "edited-template-model"
	c.Profiles[task.AccountPlatform] = p
	profiles, _ := json.Marshal(c.Profiles)
	steps := []degradationRunSQLStep{
		{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		{contains: `FROM "new_account_tests_settings"`, columns: []string{"degradation_enabled", "profiles_json"}, rows: [][]driver.Value{{enabled, string(profiles)}}},
	}
	if enabled {
		steps = append(steps, degradationRunSQLStep{contains: `FROM "relay_accounts"`, columns: []string{"external_id", "type", "platform"}, rows: [][]driver.Value{{int64(11), auth, platform}}})
	}
	return steps
}
func onceStationRead(t *testing.T, s *Service) degradationRunSQLStep {
	t.Helper()
	encrypted, err := s.cipher.Encrypt("fixture-admin-key")
	if err != nil {
		t.Fatal(err)
	}
	return degradationRunSQLStep{contains: `FROM "relay_stations"`, columns: []string{"id", "base_url", "api_key_cipher"}, rows: [][]driver.Value{{int64(1), "https://cache-probe.invalid", encrypted}}}
}
func onceFinishStep(t *testing.T, table, status string, result bool) degradationRunSQLStep {
	t.Helper()
	return degradationRunSQLStep{contains: `UPDATE "` + table + `"`, check: func(ctx context.Context, q string, args []driver.NamedValue) {
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 11*time.Second {
			t.Fatal("unbounded task persistence")
		}
		found, reason, hasResult := false, false, false
		for _, arg := range args {
			if text, ok := arg.Value.(string); ok {
				found = found || text == status
				reason = reason || strings.Contains(text, "未发送请求")
				hasResult = hasResult || strings.HasPrefix(text, `{"result_ids":`)
				if strings.Contains(text, "private-provider") {
					t.Fatal("raw error persisted", text)
				}
			}
		}
		if !found || !strings.Contains(q, `status =`) {
			t.Fatalf("wrong task finish: %s %+v", q, args)
		}
		if result != hasResult {
			t.Fatalf("unexpected/missing result reference: %+v", args)
		}
		if !result && status != "pending" && !reason {
			t.Fatalf("missing durable zero-request reason: %+v", args)
		}
	}}
}

func TestNewAccountDegradationWorkerMissingModelsNeverGenerateOrCreateHistory(t *testing.T) {
	for _, tc := range []struct {
		name, models, auth, platform, status string
		code                                 int
	}{
		{"missing-primary", `["gpt-once-other","selected-judge"]`, "apikey", "openai", "skipped", 200},
		{"missing-judge", `["gpt-once"]`, "apikey", "openai", "skipped", 200},
		{"empty", `[]`, "apikey", "openai", "skipped", 200},
		{"lookup-error", `[]`, "apikey", "openai", "failed", 503},
		{"unsupported-local-auth", `[]`, "oauth", "openai", "skipped", 200},
		{"changed-platform", `[]`, "apikey", "anthropic", "skipped", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paid, admin := 0, 0
			s := newAccountCacheIntegrationService(t, 0, func(r *http.Request) (int, string) {
				if r.Method == http.MethodPost {
					paid++
					t.Fatalf("skip made paid request %s", r.URL.Path)
				}
				if r.URL.Path != "/api/v1/admin/accounts/11/models" {
					t.Fatalf("unexpected admin request %s", r.URL.Path)
				}
				admin++
				return tc.code, `{"code":0,"data":` + tc.models + `,"message":"private-provider"}`
			})
			task := onceQualityFixture("openai", "both")
			steps := onceQualityClaimSteps(&task)
			steps = append(steps, onceQualityAllowedSteps(task, true, tc.platform, tc.auth)...)
			if tc.auth == "apikey" && tc.platform == "openai" {
				steps = append(steps, onceStationRead(t, s))
			}
			steps = append(steps, onceFinishStep(t, "account_degradation_tasks", tc.status, false))
			steps = append(steps, onceQualityClaimSteps(nil)...)
			steps = append(steps, onceQualityClaimSteps(nil)...)
			s.stations, _ = newDegradationRunSQL(t, steps...)
			for i := 0; i < 2; i++ {
				if err := s.RunDueNewAccountDegradationTests(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if paid != 0 {
				t.Fatal(paid)
			}
			if tc.auth != "apikey" && admin != 0 {
				t.Fatal("unsupported auth performed model lookup")
			}
		})
	}
}

func TestNewAccountCacheWorkerMissingModelsIncludingSecondPreflightNeverGenerate(t *testing.T) {
	for _, tc := range []struct {
		name, models, status string
		code                 int
		disappear            bool
	}{
		{"primary", `["mapped-candidate","candidate-other"]`, "skipped", 200, false},
		{"empty", `[]`, "skipped", 200, false},
		{"lookup-error", `[]`, "failed", 503, false},
		{"disappeared-before-generation", `["candidate"]`, "skipped", 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paid, modelReads := 0, 0
			s := newAccountCacheIntegrationService(t, 0, func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case "/api/v1/admin/accounts/11/models":
					modelReads++
					models := tc.models
					if tc.disappear && modelReads > 1 {
						models = `[]`
					}
					return tc.code, `{"code":0,"data":` + models + `}`
				case "/api/v1/admin/accounts/11":
					return 200, accountCacheIntegrationAccount("openai")
				default:
					paid++
					t.Fatalf("zero-paid path called %s", r.URL.Path)
					return 500, "{}"
				}
			})
			steps := autoCacheClaimSteps()
			steps = append(steps, autoCacheAllowedSteps(true, "openai")...)
			reads := 1
			if tc.disappear {
				reads = 4
			}
			for i := 0; i < reads; i++ {
				steps = append(steps, onceStationRead(t, s))
			}
			steps = append(steps, onceFinishStep(t, "account_cache_tasks", tc.status, false), degradationRunSQLStep{contains: `UPDATE "account_cache_tasks"`}, degradationRunSQLStep{contains: `FROM "account_cache_tasks"`, columns: []string{"id"}})
			s.stations, _ = newDegradationRunSQL(t, steps...)
			if err := s.RunDueNewAccountCacheTests(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := s.RunDueNewAccountCacheTests(context.Background()); err != nil {
				t.Fatal(err)
			}
			if paid != 0 {
				t.Fatal(paid)
			}
			if tc.disappear && modelReads != 2 {
				t.Fatalf("missing second preflight: %d", modelReads)
			}
		})
	}
}

func onceOrdinaryQualitySteps(t *testing.T, s *Service, id uint, model string) []degradationRunSQLStep {
	t.Helper()
	var token string
	leaseColumns := []string{"id", "station_id", "account_external_id", "lease_token", "lease_until"}
	finishRows := [][]driver.Value{{int64(7), int64(1), int64(11), "", time.Now().Add(12 * time.Minute)}}
	return []degradationRunSQLStep{
		{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		{contains: `FROM "relay_accounts"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(2)}}},
		{contains: `ON CONFLICT`, columns: []string{"id"}},
		{contains: `FOR UPDATE`, columns: leaseColumns, rows: [][]driver.Value{{int64(7), int64(1), int64(11), "", nil}}},
		{contains: `UPDATE "account_degradation_runs"`, check: func(_ context.Context, _ string, args []driver.NamedValue) {
			for _, arg := range args {
				if text, ok := arg.Value.(string); ok && len(text) == 48 {
					token = text
				}
			}
		}},
		{contains: `FROM "relay_stations"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(1)}}},
		{contains: `FROM "degradation_prompt_settings"`, columns: []string{"candy_prompt", "candy_expected_answer", "pelican_prompt", "pelican_reference"}, rows: [][]driver.Value{{"candy question", "42", "drawing question", "reference standard"}}},
		onceStationRead(t, s),
		{contains: `FOR UPDATE`, columns: leaseColumns, rows: finishRows, check: func(_ context.Context, _ string, _ []driver.NamedValue) { finishRows[0][3] = token }},
		{contains: `INSERT INTO "account_degradation_results"`, columns: []string{"id"}, rows: [][]driver.Value{{int64(id)}}, check: func(_ context.Context, _ string, args []driver.NamedValue) {
			correct := false
			for _, arg := range args {
				correct = correct || arg.Value == model
				if arg.Value == "edited-template-model" {
					t.Fatal("queued task retargeted")
				}
			}
			if !correct {
				t.Fatal("selected model missing", args)
			}
		}},
		{contains: `DELETE FROM "account_degradation_results"`, check: func(_ context.Context, _ string, args []driver.NamedValue) {
			found := false
			for _, arg := range args {
				found = found || arg.Value == int64(7)
			}
			if !found {
				t.Fatal("snapshot history limit not honored", args)
			}
		}},
		{contains: `UPDATE "account_degradation_runs"`},
	}
}

func TestNewAccountDegradationWorkerNativeSelectedModelsBothQuestionsOnlyOnce(t *testing.T) {
	for _, tc := range []struct {
		platform, method string
		calls            int
	}{{"openai", "both", 3}, {"anthropic", "both", 3}, {"openai", "candy", 1}} {
		t.Run(tc.platform+"/"+tc.method, func(t *testing.T) {
			task := onceQualityFixture(tc.platform, tc.method)
			if tc.method == "candy" {
				var template storage.AccountDegradationConfig
				_ = json.Unmarshal([]byte(task.TemplateJSON), &template)
				template.JudgeModel = "unavailable-unused-judge"
				raw, _ := json.Marshal(template)
				task.TemplateJSON = string(raw)
			}
			calls := []string{}
			s := newAccountCacheIntegrationService(t, 0, func(r *http.Request) (int, string) {
				switch r.URL.Path {
				case "/api/v1/admin/accounts/11/models":
					return 200, fmt.Sprintf(`{"code":0,"data":[%q,"selected-judge"]}`, task.Model)
				case "/api/v1/admin/accounts/11":
					return 200, accountCacheIntegrationAccount(tc.platform)
				case "/v1/messages", "/v1/chat/completions":
					if (tc.platform == "anthropic") != (r.URL.Path == "/v1/messages") {
						t.Fatal("cross-platform native route", r.URL.Path)
					}
					var body struct {
						Model string `json:"model"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					calls = append(calls, body.Model)
					answer := "42"
					if tc.method == "both" {
						if len(calls) == 1 {
							answer = "<html><svg/></html>"
						} else if len(calls) == 2 {
							answer = `{"status":"normal","reason":"matches reference"}`
						}
					}
					if tc.platform == "anthropic" {
						return 200, fmt.Sprintf(`{"stop_reason":"end_turn","content":[{"type":"text","text":%q}]}`, answer)
					}
					return 200, fmt.Sprintf(`{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, answer)
				default:
					t.Fatalf("automatic quality must not use admin test/group/other route %s", r.URL.Path)
					return 500, "{}"
				}
			})
			steps := onceQualityClaimSteps(&task)
			steps = append(steps, onceQualityAllowedSteps(task, true, tc.platform, "apikey")...)
			steps = append(steps, onceStationRead(t, s), onceStationRead(t, s))
			steps = append(steps, onceOrdinaryQualitySteps(t, s, 99, task.Model)...)
			if tc.method == "both" {
				steps = append(steps, onceOrdinaryQualitySteps(t, s, 100, task.Model)...)
			}
			steps = append(steps, onceFinishStep(t, "account_degradation_tasks", "completed", true))
			steps = append(steps, onceQualityClaimSteps(nil)...)
			steps = append(steps, onceQualityClaimSteps(nil)...)
			s.stations, _ = newDegradationRunSQL(t, steps...)
			for i := 0; i < 2; i++ {
				if err := s.RunDueNewAccountDegradationTests(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if len(calls) != tc.calls || calls[0] != task.Model {
				t.Fatalf("calls=%+v", calls)
			}
			if tc.method == "both" && (calls[1] != "selected-judge" || calls[2] != task.Model) {
				t.Fatalf("wrong primary/judge/method models: %+v", calls)
			}
		})
	}
}

func TestNewAccountDegradationWorkerNoOverlap(t *testing.T) {
	s := &Service{}
	s.newAccountDegradationMu.Lock()
	defer s.newAccountDegradationMu.Unlock()
	if err := s.RunDueNewAccountDegradationTests(context.Background()); err != nil {
		t.Fatal(err)
	}
}
