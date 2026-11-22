package api

import (
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const newAccountProfilesOnlyJSON = `{"degradation_enabled":true,"cache_enabled":true,"profiles":{"openai":{"degradation_enabled":true,"cache_enabled":false,"degradation":{"method":"both","model":"gpt-quality","judge_model":"gpt-judge","protocol":"responses","history_limit":7},"cache":{"protocol":"auto","rounds":3}},"anthropic":{"degradation_enabled":false,"cache_enabled":true,"degradation":{},"cache":{"model":"claude-cache","protocol":"anthropic","rounds":5}}}}`

func TestNewAccountProfilesOnlyStrictDecode(t *testing.T) {
	c, err := decodeNewAccountTests(strings.NewReader(newAccountProfilesOnlyJSON))
	if err != nil || !c.Profiles["openai"].DegradationEnabled || c.Profiles["openai"].CacheEnabled || c.Profiles["anthropic"].DegradationEnabled || !c.Profiles["anthropic"].CacheEnabled || c.Profiles["anthropic"].Cache.Rounds != 5 {
		t.Fatalf("profiles-only: %+v %v", c, err)
	}
	legacy, err := decodeNewAccountTests(strings.NewReader(newAccountTestsJSON(true, true)))
	if err != nil || !legacy.Profiles["openai"].DegradationEnabled || legacy.Profiles["anthropic"].DegradationEnabled || !legacy.Profiles["anthropic"].CacheEnabled {
		t.Fatalf("omitted profiles failed legacy inference: %+v %v", legacy, err)
	}
	// An explicit profile map overrides even valid legacy models. Missing types
	// normalize disabled instead of silently inheriting any compatibility model.
	for _, body := range []string{
		`{"degradation_enabled":false,"cache_enabled":false,"profiles":{}}`,
		`{"degradation_enabled":false,"cache_enabled":false,"profiles":{"openai":{"degradation_enabled":false,"cache_enabled":false,"degradation":{},"cache":{}}}}`,
	} {
		c, err := decodeNewAccountTests(strings.NewReader(body))
		if err != nil || len(c.Profiles) != 2 || c.Profiles["anthropic"].CacheEnabled || c.Profiles["anthropic"].DegradationEnabled {
			t.Fatalf("explicit empty/missing selection: %+v %v", c, err)
		}
	}
}

func TestNewAccountProfilesStrictRejectsEveryObjectLevelAndAliases(t *testing.T) {
	base := newAccountProfilesOnlyJSON
	invalid := []string{
		`{"degradation_enabled":true,"cache_enabled":true,"profiles":{}}`,
		`{"degradation_enabled":true,"cache_enabled":false,"degradation":{"model":"gpt-legacy"},"cache":{},"profiles":{"anthropic":{"degradation_enabled":false,"cache_enabled":false,"degradation":{},"cache":{}}}}`,
		strings.Replace(base, `"profiles":{`, `"profiles":null,"ignored":{`, 1),
		strings.Replace(base, `"openai":{`, `"gemini":{`, 1),
		strings.Replace(base, `"openai":{`, `"openai":null,"openai":{`, 1),
		strings.Replace(base, `"cache_enabled":false`, `"cache_enabled":null`, 1),
		strings.Replace(base, `"model":"gpt-quality"`, `"model":"gpt-quality","model":"other"`, 1),
		strings.Replace(base, `"model":"gpt-quality"`, `"model":""`, 1),
		strings.Replace(base, `"judge_model":"gpt-judge"`, `"judge_model":"bad\njudge"`, 1),
		strings.Replace(base, `"protocol":"responses"`, `"protocol":"anthropic"`, 1),
		strings.Replace(base, `"protocol":"anthropic"`, `"protocol":"chat"`, 1),
		strings.Replace(base, `"rounds":5`, `"rounds":0`, 1),
		strings.Replace(base, `"rounds":5`, `"rounds":6`, 1),
		strings.Replace(base, `"degradation":{}`, `"degradation":{"effort":"invalid"}`, 1),
		strings.Replace(base, `"cache_enabled":true`, `"cache_enabled":false,"CACHE_ENABLED":true`, 1),
		strings.Replace(base, `"cache_enabled":true`, `"CACHE_ENABLED":true`, 1),
		strings.Replace(base, `"profiles":`, `"Profiles":`, 1),
		strings.Replace(base, `"cache_enabled":false`, `"CACHE_ENABLED":false`, 1),
		strings.Replace(base, `"cache_enabled":false`, `"cache_enabled":false,"CACHE_ENABLED":true`, 1),
		strings.Replace(base, `"openai":`, `"OPENAI":`, 1),
		strings.Replace(base, `"degradation_enabled":true`, `"degradation_enabled":true,"DEGRADATION_ENABLED":false`, 2),
		strings.Replace(base, `"model":"gpt-quality"`, `"Model":"gpt-quality"`, 1),
		strings.Replace(base, `"model":"gpt-quality"`, `"model":"gpt-quality","MODEL":"other"`, 1),
		strings.Replace(base, `"rounds":5`, `"Rounds":0`, 1),
		strings.Replace(base, `"rounds":5`, `"rounds":5,"ROUNDS":0`, 1),
		base + ` {}`, base + ` null`, base + strings.Repeat(" ", 16*1024),
		strings.Replace(base, "gpt-quality", string([]byte{0xff}), 1),
	}
	for i, body := range invalid {
		if _, err := decodeNewAccountTests(strings.NewReader(body)); err == nil {
			t.Errorf("accepted unsafe body #%d: %s", i, body)
		}
	}
}

func TestNewAccountProfilesOnlyPutPersistsNormalizedWithoutPaidCalls(t *testing.T) {
	r, _ := newAccountTestsAPI(t, degradationAPIStationStep(),
		degradationAPISQLStep{contains: `INSERT INTO "new_account_tests_settings"`},
		degradationAPISQLStep{contains: `FROM "new_account_tests_settings"`, columns: []string{"station_id", "baseline_initialized"}, rows: [][]driver.Value{{int64(1), true}}},
		degradationAPISQLStep{contains: `UPDATE "new_account_tests_settings"`, check: func(_ string, args []driver.NamedValue) {
			profiles := false
			for _, arg := range args {
				if text, ok := arg.Value.(string); ok && strings.Contains(text, `"openai"`) && strings.Contains(text, `"claude-cache"`) {
					profiles = true
				}
			}
			if !profiles {
				t.Fatal("did not persist independent profiles", args)
			}
		}},
		degradationAPISQLStep{contains: `UPDATE "account_degradation_tasks"`},
		degradationAPISQLStep{contains: `UPDATE "account_cache_tasks"`},
	)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/api/relay-stations/1/new-account-tests", strings.NewReader(newAccountProfilesOnlyJSON)))
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), `"profiles":{"anthropic":`) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestNewAccountDegradationLatestReturnsSkippedOrNull(t *testing.T) {
	for _, found := range []bool{false, true} {
		task := degradationAPISQLStep{contains: `FROM "account_degradation_tasks"`, columns: []string{"id", "station_id", "account_external_id", "account_platform", "model", "status", "reason"}}
		if found {
			task.rows = [][]driver.Value{{int64(5), int64(1), int64(11), "anthropic", "claude-selected", "skipped", "所选模型不在账号列表；未发送请求"}}
		}
		r, _ := newAccountTestsAPI(t, degradationAPIStationStep(), task)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/relay-stations/1/accounts/11/degradation-test/latest", nil))
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if found && (!strings.Contains(w.Body.String(), `"status":"skipped"`) || !strings.Contains(w.Body.String(), `"result":null`) || !strings.Contains(w.Body.String(), `"account_type":"anthropic"`)) {
			t.Fatal(w.Body.String())
		}
		if !found && strings.TrimSpace(w.Body.String()) != `{"data":null}` {
			t.Fatal(w.Body.String())
		}
	}
}
